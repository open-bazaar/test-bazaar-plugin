package bcnacceptance

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
)

// FixtureAuditTap is the starlink fixture that forwards the node's audit records and
// harness events to an AuditTap; a node needs it installed and configured with
// AuditTapConfig, since bcn no longer writes audit records to its log.
const FixtureAuditTap = "e2e-audit-tap"

// AuditTap collects what the e2e-audit-tap starlink posts, in arrival order, across
// every node run that points at it.
type AuditTap struct {
	srv    *http.Server
	url    string
	mu     sync.Mutex
	events []AuditEvent
	ready  int // how many tap starlinks have subscribed so far
}

// NewAuditTap listens on 127.0.0.1 for the tap starlink.
func NewAuditTap() (*AuditTap, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	t := &AuditTap{url: "http://" + ln.Addr().String()}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /audit", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ev, ok := parseAuditRecord(body); ok {
			t.mu.Lock()
			t.events = append(t.events, ev)
			t.mu.Unlock()
		}
	})
	mux.HandleFunc("POST /ready", func(http.ResponseWriter, *http.Request) {
		t.mu.Lock()
		t.ready++
		t.mu.Unlock()
	})
	t.srv = &http.Server{Handler: mux}
	go func() { _ = t.srv.Serve(ln) }()
	return t, nil
}

// URL is the base URL to configure the tap starlink with.
func (t *AuditTap) URL() string { return t.url }

// Close stops the tap.
func (t *AuditTap) Close() error { return t.srv.Close() }

func (t *AuditTap) readies() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ready
}

func (t *AuditTap) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.events)
}

func (t *AuditTap) since(n int) []AuditEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n >= len(t.events) {
		return nil
	}
	return append([]AuditEvent(nil), t.events[n:]...)
}

func parseAuditRecord(raw []byte) (AuditEvent, bool) {
	var ev AuditEvent
	if json.Unmarshal(raw, &ev) != nil || ev.Name == "" {
		return AuditEvent{}, false
	}
	if len(ev.RawPayload) > 0 && ev.RawPayload[0] == '{' {
		_ = json.Unmarshal(ev.RawPayload, &ev.Payload)
	}
	return ev, true
}
