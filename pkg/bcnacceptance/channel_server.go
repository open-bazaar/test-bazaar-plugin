package bcnacceptance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// OutboundMsg records one message delivered by BCN through channel-e2e.
type OutboundMsg struct {
	ID      string `json:"id"`
	Target  string `json:"target"`
	Body    string `json:"body"`
	ReplyTo string `json:"replyToId,omitempty"`
}

// PromptRecord records one approval interaction prompt delivered to channel-e2e.
type PromptRecord struct {
	PromptID       string `json:"promptId"`
	Target         string `json:"target"`
	AllowedActorID string `json:"allowedActorId"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Actions        []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"actions"`
	DecisionAction string `json:"decisionAction"`
}

// HasPromptAction reports whether pr offers an action with actionID.
func HasPromptAction(pr PromptRecord, actionID string) bool {
	for _, a := range pr.Actions {
		if a.ID == actionID {
			return true
		}
	}
	return false
}

// E2EChannelServer implements the HTTP loopback server paired with fixtures/channel.
type E2EChannelServer struct {
	srv *httptest.Server

	mu         sync.Mutex
	inboundQ   []map[string]any
	inboundSig chan struct{}
	outbound   []OutboundMsg
	prompts    []PromptRecord
	cancels    []string
	decideFn   func(prompt PromptRecord) string
}

// NewE2EChannelServer starts a local HTTP loopback channel server.
func NewE2EChannelServer() *E2EChannelServer {
	c := &E2EChannelServer{
		inboundSig: make(chan struct{}, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/poll", func(w http.ResponseWriter, r *http.Request) {
		items := c.drainInbound()
		if len(items) == 0 {
			select {
			case <-c.inboundSig:
				items = c.drainInbound()
			case <-time.After(1500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if items == nil {
			items = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(items)
	})
	mux.HandleFunc("/outbound", func(w http.ResponseWriter, r *http.Request) {
		var m OutboundMsg
		_ = json.NewDecoder(r.Body).Decode(&m)
		c.mu.Lock()
		c.outbound = append(c.outbound, m)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/prompt", func(w http.ResponseWriter, r *http.Request) {
		var pr PromptRecord
		_ = json.NewDecoder(r.Body).Decode(&pr)
		c.mu.Lock()
		fn := c.decideFn
		c.mu.Unlock()
		actionID := "approve:once"
		if fn != nil {
			actionID = fn(pr)
		}
		pr.DecisionAction = actionID
		c.mu.Lock()
		c.prompts = append(c.prompts, pr)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"actionId":    actionID,
			"responderId": pr.AllowedActorID,
		})
	})
	mux.HandleFunc("/cancel", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PromptID string `json:"promptId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.mu.Lock()
		c.cancels = append(c.cancels, body.PromptID)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	c.srv = httptest.NewServer(mux)
	return c
}

// Close shuts down the HTTP loopback server.
func (c *E2EChannelServer) Close() {
	if c.srv != nil {
		c.srv.Close()
	}
}

// URL returns the base HTTP URL for fixtures/channel.
func (c *E2EChannelServer) URL() string {
	return c.srv.URL
}

// SetDecisionFunc installs the approval decision callback for incoming prompts.
func (c *E2EChannelServer) SetDecisionFunc(fn func(PromptRecord) string) {
	c.mu.Lock()
	c.decideFn = fn
	c.mu.Unlock()
}

func (c *E2EChannelServer) drainInbound() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.inboundQ) == 0 {
		return nil
	}
	out := c.inboundQ
	c.inboundQ = nil
	return out
}

// PushDM enqueues a synthetic human DM message for BCN to pick up.
func (c *E2EChannelServer) PushDM(msgID, body string) {
	ev := map[string]any{
		"type":            "message",
		"target":          "dm:tester",
		"conversationKey": "e2e:dm:tester",
		"kind":            "dm",
		"displayName":     "Tester",
		"providerMsgId":   msgID,
		"senderId":        "tester",
		"senderHandle":    "tester",
		"senderName":      "Tester",
		"senderType":      "human",
		"body":            body,
		"mentionsAgent":   true,
		"timestampMs":     time.Now().UnixMilli(),
	}
	c.mu.Lock()
	c.inboundQ = append(c.inboundQ, ev)
	c.mu.Unlock()
	select {
	case c.inboundSig <- struct{}{}:
	default:
	}
}

// OutboundCount returns the number of outbound messages received so far.
func (c *E2EChannelServer) OutboundCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.outbound)
}

// OutboundSince returns a snapshot of outbound messages recorded from idx onward.
func (c *E2EChannelServer) OutboundSince(idx int) []OutboundMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx >= len(c.outbound) {
		return nil
	}
	out := make([]OutboundMsg, len(c.outbound)-idx)
	copy(out, c.outbound[idx:])
	return out
}

// PromptsCount returns the number of interaction prompts received so far.
func (c *E2EChannelServer) PromptsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.prompts)
}

// PromptsSince returns a snapshot of interaction prompts recorded from idx onward.
func (c *E2EChannelServer) PromptsSince(idx int) []PromptRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx >= len(c.prompts) {
		return nil
	}
	out := make([]PromptRecord, len(c.prompts)-idx)
	copy(out, c.prompts[idx:])
	return out
}
