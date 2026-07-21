// Package eventrelay relays UPnP GENA events between a physical renderer and
// controllers subscribed to the proxy's virtual renderer.
package eventrelay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dlna-transcoding-proxy/internal/soaprelay"
)

const defaultTimeoutSeconds = 1800

type subscriber struct {
	callback string
	expires  time.Time
	seq      uint32
}

// Relay maintains subscriptions for one UPnP evented service.
type Relay struct {
	serviceName   string
	upstreamURL   string
	callbackURL   string
	streamBaseURL string
	logger        *slog.Logger
	client        *http.Client

	mu          sync.Mutex
	subscribers map[string]*subscriber
	upstreamSID string
	started     bool
	cancel      context.CancelFunc
}

// streamBaseURL is the renderer's own externally-reachable base URL (e.g.
// "http://192.168.100.177:8200/AVR171", same value soaprelay.Relay was
// built with) — needed so NOTIFY bodies forwarded from the physical
// renderer can have our /stream proxy URLs restored back to the original
// source URLs before reaching controllers (see soaprelay.RestoreOriginalURIs).
func New(serviceName, upstreamURL, callbackURL, streamBaseURL string, logger *slog.Logger) *Relay {
	return &Relay{
		serviceName: serviceName, upstreamURL: upstreamURL, callbackURL: callbackURL,
		streamBaseURL: streamBaseURL,
		logger:        logger, client: &http.Client{Timeout: 10 * time.Second},
		subscribers: map[string]*subscriber{},
	}
}

// Start subscribes to the physical renderer and renews the subscription in
// the background. It is safe to call more than once.
func (er *Relay) Start(parent context.Context) {
	er.mu.Lock()
	if er.started {
		er.mu.Unlock()
		return
	}
	er.started = true
	ctx, cancel := context.WithCancel(parent)
	er.cancel = cancel
	er.mu.Unlock()
	go er.run(ctx)
}

func (er *Relay) Stop() {
	er.mu.Lock()
	if er.cancel != nil {
		er.cancel()
	}
	er.mu.Unlock()
}

func (er *Relay) run(ctx context.Context) {
	for {
		timeout, err := er.subscribe(ctx)
		if err != nil {
			er.logger.Warn("upstream GENA subscribe failed; retrying", "service", er.serviceName, "err", err)
			timeout = 30 * time.Second
		}
		// Renew halfway through the lease, bounded to leave room for retries.
		delay := timeout / 2
		if delay > 10*time.Minute {
			delay = 10 * time.Minute
		}
		if delay < 5*time.Second {
			delay = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (er *Relay) subscribe(ctx context.Context) (time.Duration, error) {
	er.mu.Lock()
	sid := er.upstreamSID
	er.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, "SUBSCRIBE", er.upstreamURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("TIMEOUT", fmt.Sprintf("Second-%d", defaultTimeoutSeconds))
	if sid == "" {
		req.Header.Set("CALLBACK", "<"+er.callbackURL+">")
		req.Header.Set("NT", "upnp:event")
	} else {
		req.Header.Set("SID", sid)
	}
	resp, err := er.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	newSID := resp.Header.Get("SID")
	if newSID == "" {
		return 0, fmt.Errorf("upstream response has no SID")
	}
	er.mu.Lock()
	er.upstreamSID = newSID
	er.mu.Unlock()
	timeout := parseTimeout(resp.Header.Get("TIMEOUT"))
	er.logger.Info("upstream GENA subscribed", "service", er.serviceName, "sid", newSID, "timeout", timeout.String())
	return timeout, nil
}

// DownstreamHandler accepts controller SUBSCRIBE/UNSUBSCRIBE requests.
func (er *Relay) DownstreamHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "SUBSCRIBE":
		er.subscribeDownstream(w, r)
	case "UNSUBSCRIBE":
		er.mu.Lock()
		delete(er.subscribers, r.Header.Get("SID"))
		er.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "method not allowed on event endpoint", http.StatusMethodNotAllowed)
	}
}

func (er *Relay) subscribeDownstream(w http.ResponseWriter, r *http.Request) {
	timeout := parseTimeout(r.Header.Get("TIMEOUT"))
	sid := r.Header.Get("SID")
	er.mu.Lock()
	defer er.mu.Unlock()
	if sid != "" {
		if sub, ok := er.subscribers[sid]; ok {
			sub.expires = time.Now().Add(timeout)
		} else {
			http.Error(w, "unknown SID", http.StatusPreconditionFailed)
			return
		}
	} else {
		callback := strings.Trim(strings.TrimSpace(r.Header.Get("CALLBACK")), "<>")
		if callback == "" || !strings.HasPrefix(callback, "http") {
			http.Error(w, "missing CALLBACK", http.StatusPreconditionFailed)
			return
		}
		sid = "uuid:" + randomHex(16)
		er.subscribers[sid] = &subscriber{callback: callback, expires: time.Now().Add(timeout)}
	}
	w.Header().Set("SID", sid)
	w.Header().Set("TIMEOUT", fmt.Sprintf("Second-%d", int(timeout.Seconds())))
	w.WriteHeader(http.StatusOK)
}

// UpstreamNotifyHandler receives NOTIFY from the physical renderer and
// republishes the body unchanged to every live downstream subscriber.
func (er *Relay) UpstreamNotifyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "NOTIFY" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read event", http.StatusBadRequest)
		return
	}
	body = soaprelay.RestoreOriginalURIs(er.streamBaseURL, body)
	w.WriteHeader(http.StatusOK)
	for sid, sub := range er.snapshotSubscribers() {
		go er.publish(sid, sub, body)
	}
}

func (er *Relay) snapshotSubscribers() map[string]subscriber {
	er.mu.Lock()
	defer er.mu.Unlock()
	now := time.Now()
	result := map[string]subscriber{}
	for sid, sub := range er.subscribers {
		if now.After(sub.expires) {
			delete(er.subscribers, sid)
			continue
		}
		result[sid] = *sub
	}
	return result
}

func (er *Relay) publish(sid string, sub subscriber, body []byte) {
	seq := atomic.AddUint32(&sub.seq, 1) - 1
	req, err := http.NewRequest("NOTIFY", sub.callback, bytes.NewReader(body))
	if err != nil {
		er.logger.Warn("build downstream GENA notify failed", "service", er.serviceName, "err", err)
		return
	}
	req.Header.Set("CONTENT-TYPE", `text/xml; charset="utf-8"`)
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("NTS", "upnp:propchange")
	req.Header.Set("SID", sid)
	req.Header.Set("SEQ", strconv.FormatUint(uint64(seq), 10))
	resp, err := er.client.Do(req)
	if err != nil {
		er.logger.Warn("downstream GENA notify failed", "service", er.serviceName, "err", err)
		return
	}
	resp.Body.Close()
}

func parseTimeout(value string) time.Duration {
	value = strings.TrimSpace(strings.TrimPrefix(value, "Second-"))
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		seconds = defaultTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

func randomHex(n int) string { b := make([]byte, n); _, _ = rand.Read(b); return hex.EncodeToString(b) }
