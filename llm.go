package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/donovanhide/eventsource"
	"github.com/labstack/echo/v4"
	"github.com/rkfg/authproxy/metrics"
	"github.com/rkfg/authproxy/progress"
	"github.com/rkfg/authproxy/proxy"
	"github.com/rkfg/authproxy/servicequeue"
)

type llmbalancer struct {
	proxy         echo.MiddlewareFunc
	target        *url.URL
	client        http.Client
	sq            *servicequeue.ServiceQueue
	metricUpdater chan<- metrics.MetricUpdate
	// controls reports the running LLM task to the /q status page (the bar
	// color for the API key in use, and the generated-token count). It is the
	// same interface the queue join handlers use; nil disables the reporting.
	controls progress.QueueControls
	apiKey   string
	model    string
}

// isVIPKey reports whether the API key is a configured VIP key (llm_vip_keys),
// matched by its SHA-256 hash against vipKeys. The argument is the Authorization
// header value: both the bare key (the documented form, "Bearer " scheme
// stripped) and the header as the client sent it are hashed, so a digest of
// either matches. No key is VIP until the config lists one.
func isVIPKey(authorization string) bool {
	for _, variant := range apiKeyVariants(authorization) {
		if vipKeys[sha256.Sum256([]byte(variant))] {
			return true
		}
	}
	return false
}

// llmGraceDelay returns how long the LLM keeps holding the service slot after
// its last request body closes — the WAIT state, during which the model stays
// loaded and nothing else gets the GPU. Only VIP keys get that hold, for
// llm_vip_grace_period; every other key frees the slot at once, so whatever is
// queued (another model, another GPU service) starts right away. Non-POST
// requests and paths that are not /completions or /embeddings never hold.
func llmGraceDelay(req *http.Request) time.Duration {
	if req.Method == "POST" &&
		(strings.Contains(req.URL.Path, "/completions") || strings.Contains(req.URL.Path, "/embeddings")) &&
		isVIPKey(req.Header.Get("Authorization")) {
		return vipGracePeriod
	}
	return 0
}

// llmHoldLimit returns how long the request's key may keep holding the service
// slot from the moment it takes it — the hold deadline, not an idle timeout. A
// VIP key is unbounded (0): the hold is what keeps its model loaded, and it is
// bounded between requests by llm_vip_grace_period. Every other key is bounded
// by llm_nonvip_max_hold, because the bound is what stops a key from keeping
// the GPU with a steady stream of parallel requests.
func llmHoldLimit(authorization string) time.Duration {
	if isVIPKey(authorization) {
		return 0
	}
	return nonVIPMaxHold
}

func isLLMPath(path string) bool {
	return (strings.HasSuffix(path, "/v1/chat/completions") || strings.HasSuffix(path, "/v1/completions") ||
		strings.HasSuffix(path, "/v1/internal/encode") || strings.HasSuffix(path, "/v1/embeddings") || strings.HasPrefix(path, "/upstream/")) && !strings.HasSuffix(path, ".js")
}

// llmUnloadTimeout bounds the unload call. It runs inside a queue handover and
// under the queue lock, so a llama-swap that is down or unreachable must not
// hold every other service behind it.
const llmUnloadTimeout = 10 * time.Second

// unloadModel asks llama-swap to drop the model it holds, freeing VRAM for the
// service taking the slot. The failure is logged, not returned: the caller is a
// handover that has to proceed whatever llama-swap says.
func (b *llmbalancer) unloadModel() {
	ctx, cancel := context.WithTimeout(context.Background(), llmUnloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.target.JoinPath("/unload").String(), nil)
	if err != nil {
		log.Printf("LLM unload: %s", err)
		return
	}
	resp, err := b.client.Do(req)
	if err != nil {
		log.Printf("LLM unload: %s", err)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	// A wrong path answers 404 without any transport error, which would otherwise
	// look like a successful unload.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		log.Printf("LLM unload: %s returned %s", req.URL, resp.Status)
	}
}

// startupCleanup is the cleanup armed when authproxy starts, as though
// llama-swap had been the last service to hold the GPU slot. Its container is
// never stopped for idleness and it keeps whatever model it loaded — including
// one loaded while authproxy was down — so without this the first request for
// another GPU service runs with both models resident and OOMs.
func (b *llmbalancer) startupCleanup() *servicequeue.CleanupFunc {
	return &servicequeue.CleanupFunc{F: b.unloadModel, Service: servicequeue.LLM}
}

func NewLLMBalancer(target *url.URL, sq *servicequeue.ServiceQueue, metricUpdater chan<- metrics.MetricUpdate, controls progress.QueueControls) *llmbalancer {
	result := llmbalancer{sq: sq, target: target, metricUpdater: metricUpdater, controls: controls}
	result.proxy = proxy.NewProxyWrapper(target, result.interceptor())
	go result.startMetricCollection()
	return &result
}

// interceptor is the queue side of the LLM proxy: Before acquires the GPU slot
// for the request (chaining requests of the same key and model), After releases
// it when the response body closes. It is a method rather than a literal inside
// NewLLMBalancer so the queue behaviour can be exercised without the metrics
// subscriber that the balancer otherwise runs against llama-swap.
func (b *llmbalancer) interceptor() *proxy.Interceptor {
	sq := b.sq
	return &proxy.Interceptor{
		Before: func(c echo.Context) {
			log.Printf("LLM Req: %s %s", c.Request().Method, c.Request().URL.String())
			path := c.Request().URL.Path
			if !isLLMPath(path) {
				return
			}
			// Convert WebP to PNG in request body for VLM images
			if err := proxy.ConvertRequestIfNeeded(c); err != nil {
				log.Printf("Error converting request images: %s", err)
				// Don't fail the request, just log the error
			}
			apiKey := c.Request().Header.Get("Authorization")
			sq.Lock()
			defer sq.Unlock()
			log.Print("LLM sq locked, waiting...")
			// wait until there are no tasks to prevent concurrent model loading
			// only allow call chaining with POST methods
			if c.Request().Method == "POST" {
				// this can proceed if the service is either NONE or WAIT/LLM and the API apiKey matches (allow consequent requests from the same user to go uninterrupted)
				body, err := io.ReadAll(c.Request().Body)
				c.Request().Body = io.NopCloser(bytes.NewBuffer(body))
				model := ""
				path := c.Request().URL.Path
				if m, ok := strings.CutPrefix(path, "/upstream/"); ok {
					model = m
					if idx := strings.Index(model, "/v1/"); idx >= 0 {
						model = model[:idx]
					}
				}
				if model == "" {
					if err != nil {
						log.Printf("Error reading LLM request body: %s", err)
					} else {
						req := struct {
							Model string
						}{}
						if err := json.Unmarshal(body, &req); err != nil {
							log.Printf("Error parsing LLM request body: %s", err)
						} else {
							model = req.Model
						}
					}
				}
				var queuedLogged bool
				sq.AwaitWithPredicateAndDescription(servicequeue.LLM, true, func() bool {
					// Chain with the holder the slot has right now, not with the
					// one that held it when this request arrived. By the time the
					// slot frees, that earlier holder is gone and somebody else
					// may already own the slot: compared against it, a request
					// identical to the one that just got in could never match,
					// and it would sit out the whole VIP grace period before the
					// queue released the slot again.
					canReent := apiKey == b.apiKey && (b.model == "" || b.model == model)
					// Log once when the request must wait, instead of on every
					// re-check of the queue, which spams the log behind a normal
					// wait for another user's task to end.
					if !canReent && !queuedLogged {
						queuedLogged = true
						log.Printf("queued behind holder: my key=%q held key=%q; my model=%q held model=%q",
							apiKey, b.apiKey, model, b.model)
					}
					return canReent
				}, model)
				// don't need to make it a CV as we rely on service queue mutex
				b.apiKey = apiKey
				// A request that names no model cannot change which model is
				// held, so it must not clear the held model: with b.model empty
				// the predicate above matches every model, and an unrelated
				// request would re-enter a generation already in flight.
				if model != "" {
					b.model = model
				}
			} else {
				sq.Await(servicequeue.LLM, false)
			}
			// Bound the hold of every non-VIP key: at llm_nonvip_max_hold from the
			// moment it took the slot the queue goes back to NONE even if that key
			// still has requests in flight. The deadline is armed once per hold and
			// re-entry of the same key does not move it, which is the point: several
			// parallel threads of one key keep re-entering the slot, and were the
			// bound re-armed by that traffic the client could hold the GPU for as
			// long as it kept requests arriving. Who is queued behind it — another
			// model or another GPU service — gets the slot when it expires.
			if limit := llmHoldLimit(apiKey); limit > 0 {
				sq.SetHoldDeadline(limit)
			}
			// Attribute the status page (/q) progress bar to the API key
			// holding the slot. LLM clients authenticate with a key instead of
			// a JWT, so the color mapping is keyed by the key's digest; the key
			// itself never reaches the page.
			if b.controls != nil {
				b.controls.SetTaskColor(llmKeyColor(apiKey))
			}
			sq.Hold()
			sq.CancelCleanup() // cancel potential WAIT/LLM cleanup
			sq.CF = &servicequeue.CleanupFunc{
				F:       b.unloadModel,
				Service: servicequeue.LLM,
			}
		},
		After: sq.ServiceCloserWithAfterBody(servicequeue.LLM, func(path string) bool {
			return isLLMPath(path)
		}, time.Second*300, true, llmGraceDelay),
	}
}

type eventType struct {
	Type string
	Data string
}

type metricType struct {
	ID        uint64 `json:"id"`
	Timestamp string `json:"timestamp"`
	Model     string `json:"model"`
	Tokens    struct {
		InputTokens     uint64  `json:"input_tokens"`
		OutputTokens    uint64  `json:"output_tokens"`
		TokensPerSecond float32 `json:"tokens_per_second"`
	}
	DurationMS uint64 `json:"duration_ms"`
}

// activityEventID is the payload of an "activity" SSE event (llama-swap v240+):
// only the store row id; the full row is fetched from /api/metrics/activity.
type activityEventID struct {
	ID int `json:"id"`
}

// activityPage is the response envelope of GET /api/metrics/activity.
type activityPage struct {
	Data  []metricType `json:"data"`
	Total int          `json:"total"`
}

func (l *llmbalancer) startMetricCollection() {
	var stream *eventsource.Stream
	var err error
	for stream == nil {
		stream, err = eventsource.Subscribe(l.target.JoinPath("/api/events").String(), "")
		if err == nil {
			break
		}
		time.Sleep(time.Second * 5)
	}
	cutoff := time.Now()
	var lastID int
	for {
		select {
		case event := <-stream.Events:
			if event.Event() != "message" {
				break
			}
			e := eventType{}
			err = json.Unmarshal([]byte(event.Data()), &e)
			if err != nil {
				log.Printf("Error unmarshalling event: %s; error: %s", event.Data(), err)
				break
			}
			// llama-swap v240+: activity events are named "activity" and carry
			// only a row id; the row (with tokens) is fetched from the activity API.
			if e.Type != "activity" {
				break
			}
			var evt activityEventID
			err = json.Unmarshal([]byte(e.Data), &evt)
			if err != nil {
				log.Printf("Error unmarshalling activity event: %s; error: %s", e.Data, err)
				break
			}
			log.Printf("Activity event: id=%d lastID=%d", evt.ID, lastID)
			// llama-swap resets its activity ids on restart, and the SSE can
			// re-deliver an event. Against the high-water mark lastID the id is
			// one of: lower → counter restarted, reset and catch up; equal →
			// duplicate (already processed), skip; higher → new, process it.
			if evt.ID < lastID {
				lastID = 0
			} else if evt.ID == lastID {
				break
			}
			rows, err := l.fetchActivityRows(lastID+1, evt.ID)
			if err != nil {
				log.Printf("Error fetching activity rows: %s", err)
				break
			}
			for _, m := range rows {
				// The server may return more rows than the requested
				// [min_id, max_id] range (older llama-swap versions ignore
				// min_id), so dedup on the client side against the high-water
				// mark: only rows newer than lastID are processed.
				if m.ID <= uint64(lastID) {
					continue
				}
				ts, perr := time.Parse(time.RFC3339Nano, m.Timestamp)
				if perr != nil {
					log.Printf("Error parsing timestamp %s: %s", m.Timestamp, perr)
					continue
				}
				if ts.After(cutoff) {
					log.Printf("Tokens generated: %d", m.Tokens.OutputTokens)
					l.metricUpdater <- metrics.MetricUpdate{Type: metrics.LLM_TOKENS, Value: float64(m.Tokens.OutputTokens)}
					// The same count goes to the status page, together with the
					// model that produced it: an LLM task has no progress
					// percentage, so the "model: N tokens generated" line is
					// what shows the task is running rather than hung.
					if l.controls != nil {
						l.controls.AddTokens(m.Model, m.Tokens.OutputTokens)
					}
				}
			}
			lastID = evt.ID
		case <-stream.Errors:
			continue
		}
	}
}

// fetchActivityRows returns activity rows with ids in [minID, maxID] from
// llama-swap's GET /api/metrics/activity endpoint (llama-swap v240+).
func (l *llmbalancer) fetchActivityRows(minID, maxID int) ([]metricType, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	u := l.target.JoinPath("/api/metrics/activity")
	q := u.Query()
	q.Set("min_id", strconv.Itoa(minID))
	q.Set("max_id", strconv.Itoa(maxID))
	q.Set("limit", "999")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("activity API returned status %d", resp.StatusCode)
	}
	var page activityPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, err
	}
	return page.Data, nil
}

func (l *llmbalancer) forbidden(c echo.Context) error {
	return JSONErrorMessage(c, 403, "forbidden")
}

func (l *llmbalancer) lookup(c echo.Context) error {
	return c.JSON(http.StatusOK, []string{})
}

func (l *llmbalancer) tools(c echo.Context) error {
	return c.JSON(http.StatusForbidden, map[string]any{
		"error": map[string]string{
			"message": "this feature is disabled",
			"type":    "feature_disabled",
		},
	})
}
