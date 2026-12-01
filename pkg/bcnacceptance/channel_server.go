package bcnacceptance

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// OutboundMsg is one message the node sent through the e2e-channel fixture: the
// prepare_send request as the channel received it.
type OutboundMsg struct {
	Body    string         `json:"body"`
	Request map[string]any `json:"request"`
}

// ApprovalDecision is the channel's answer to an approval request.
type ApprovalDecision struct {
	Decision string `json:"decision"`
	Scope    string `json:"scope,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// ApprovalRecord is one approval request that reached the channel and how it was
// answered.
type ApprovalRecord struct {
	RequestID     string           `json:"request_id"`
	SessionID     string           `json:"session_id"`
	TurnID        string           `json:"turn_id"`
	Action        string           `json:"action"`
	AllowedScopes []string         `json:"allowed_scopes"`
	Details       map[string]any   `json:"details"`
	Request       map[string]any   `json:"request"`
	Decision      ApprovalDecision `json:"decision"`
}

// AllowsScope reports whether the request offered scope.
func (a ApprovalRecord) AllowsScope(scope string) bool {
	for _, s := range a.AllowedScopes {
		if s == scope {
			return true
		}
	}
	return false
}

// TurnEvent is one CHANNEL_TURN event: a harness turn's progress the node announced
// to the channel.
type TurnEvent struct {
	SessionID         string         `json:"session_id"`
	TurnID            string         `json:"turn_id"`
	ProviderSessionID string         `json:"provider_session_id"`
	ProviderTurnID    string         `json:"provider_turn_id"`
	Payload           map[string]any `json:"payload"`
}

// Type is the event's payload type, such as started, completed or tool.started.
func (e TurnEvent) Type() string {
	t, _ := e.Payload["type"].(string)
	return t
}

// Call is the tool call a tool.* event carries.
func (e TurnEvent) Call() map[string]any {
	c, _ := e.Payload["call"].(map[string]any)
	return c
}

// E2EChannelServer is the chat platform behind the e2e-channel fixture: the fixture
// long-polls /updates for inbound messages and posts sends, approval requests, turn
// events and reviews back.
type E2EChannelServer struct {
	srv *httptest.Server

	mu        sync.Mutex
	inbound   []map[string]any
	signal    chan struct{}
	connected int
	outbound  []OutboundMsg
	approvals []ApprovalRecord
	turns     []TurnEvent
	reviewed  []map[string]any
	files     map[string][]byte
	decide    func(ApprovalRecord) ApprovalDecision
}

// NewE2EChannelServer starts the platform server on 127.0.0.1.
func NewE2EChannelServer() *E2EChannelServer {
	c := &E2EChannelServer{signal: make(chan struct{}, 1), files: map[string][]byte{}}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	return c
}

func (c *E2EChannelServer) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/updates":
		c.updates(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/files/"):
		c.mu.Lock()
		data, ok := c.files[strings.TrimPrefix(r.URL.Path, "/files/")]
		c.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
		return
	}
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/connected":
		c.mu.Lock()
		c.connected++
		c.mu.Unlock()
	case "/send":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		text, _ := req["body"].(string)
		c.mu.Lock()
		c.outbound = append(c.outbound, OutboundMsg{Body: text, Request: req})
		n := len(c.outbound)
		c.mu.Unlock()
		_, _ = io.WriteString(w, "out-"+itoa(n))
	case "/approval":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		rec := approvalRecord(req)
		c.mu.Lock()
		decide := c.decide
		c.mu.Unlock()
		rec.Decision = ApprovalDecision{Decision: "approved", Scope: "once"}
		if decide != nil {
			rec.Decision = decide(rec)
		}
		c.mu.Lock()
		c.approvals = append(c.approvals, rec)
		c.mu.Unlock()
		out, _ := json.Marshal(rec.Decision)
		_, _ = w.Write(out)
	case "/turn":
		var ev TurnEvent
		_ = json.Unmarshal(body, &ev)
		c.mu.Lock()
		c.turns = append(c.turns, ev)
		c.mu.Unlock()
	case "/reviewed":
		var ev map[string]any
		_ = json.Unmarshal(body, &ev)
		c.mu.Lock()
		c.reviewed = append(c.reviewed, ev)
		c.mu.Unlock()
	default:
		http.NotFound(w, r)
	}
}

// updates answers with the queued inbound messages, holding the request up to a
// second while there are none.
func (c *E2EChannelServer) updates(w http.ResponseWriter, r *http.Request) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		c.mu.Lock()
		batch := c.inbound
		c.inbound = nil
		c.mu.Unlock()
		if len(batch) > 0 {
			out, _ := json.Marshal(batch)
			_, _ = w.Write(out)
			return
		}
		select {
		case <-c.signal:
		case <-timer.C:
			_, _ = io.WriteString(w, "[]")
			return
		case <-r.Context().Done():
			return
		}
	}
}

func approvalRecord(req map[string]any) ApprovalRecord {
	rec := ApprovalRecord{Request: req}
	approval, _ := req["approval"].(map[string]any)
	rec.RequestID, _ = approval["request_id"].(string)
	rec.SessionID, _ = approval["session_id"].(string)
	rec.TurnID, _ = approval["turn_id"].(string)
	rec.Action, _ = approval["action"].(string)
	rec.Details, _ = approval["details"].(map[string]any)
	scopes, _ := approval["allowed_scopes"].([]any)
	for _, s := range scopes {
		if v, ok := s.(string); ok {
			rec.AllowedScopes = append(rec.AllowedScopes, v)
		}
	}
	return rec
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Close stops the server.
func (c *E2EChannelServer) Close() { c.srv.Close() }

// URL is the server's base URL, the fixture's server option.
func (c *E2EChannelServer) URL() string { return c.srv.URL }

// Connected is how many times a fixture instance connected.
func (c *E2EChannelServer) Connected() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// SetDecisionFunc sets how approval requests are answered; the default approves once.
func (c *E2EChannelServer) SetDecisionFunc(fn func(ApprovalRecord) ApprovalDecision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decide = fn
}

// SetFile serves data at /files/<ref>, for inbound attachments.
func (c *E2EChannelServer) SetFile(ref string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[ref] = data
}

// Push queues an inbound message, in the shape of bcn's InboundMessage.
func (c *E2EChannelServer) Push(message map[string]any) {
	c.mu.Lock()
	c.inbound = append(c.inbound, message)
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

// PushDM queues a message from the tester in a direct conversation already let in, as
// 0.3's test channel marks it, and returns its id.
func (c *E2EChannelServer) PushDM(body string) string {
	id := RandomUUID()
	c.Push(map[string]any{
		"id": id, "provider_message_id": id,
		"channel_session_id": "dm-tester", "thread_id": "dm-tester",
		"target":         map[string]any{"kind": "dm", "thread_id": "dm:tester"},
		"sender":         map[string]any{"id": "tester", "name": "Tester", "kind": "human"},
		"body":           body,
		"mentions_agent": true,
		"received_at_ms": time.Now().UnixMilli(),
		"attachments":    []any{},
		"metadata":       map[string]any{"review": "approved"},
	})
	return id
}

// OutboundCount is how many messages were sent so far.
func (c *E2EChannelServer) OutboundCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.outbound)
}

// OutboundSince returns the messages sent after the first idx.
func (c *E2EChannelServer) OutboundSince(idx int) []OutboundMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx >= len(c.outbound) {
		return nil
	}
	return append([]OutboundMsg(nil), c.outbound[idx:]...)
}

// ApprovalsCount is how many approval requests arrived so far.
func (c *E2EChannelServer) ApprovalsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.approvals)
}

// ApprovalsSince returns the approval requests after the first idx.
func (c *E2EChannelServer) ApprovalsSince(idx int) []ApprovalRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx >= len(c.approvals) {
		return nil
	}
	return append([]ApprovalRecord(nil), c.approvals[idx:]...)
}

// TurnsCount is how many turn events arrived so far.
func (c *E2EChannelServer) TurnsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.turns)
}

// TurnsSince returns the turn events after the first idx.
func (c *E2EChannelServer) TurnsSince(idx int) []TurnEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx >= len(c.turns) {
		return nil
	}
	return append([]TurnEvent(nil), c.turns[idx:]...)
}

// Reviewed returns the CONTACT_REVIEWED events the channel received.
func (c *E2EChannelServer) Reviewed() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.reviewed...)
}
