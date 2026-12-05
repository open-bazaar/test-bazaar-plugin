// Package channeltest runs the same live acceptance scenarios against real channel
// APIs. Drivers translate platform operations and receipts; this package owns the
// scenario sequencing and assertions.
package channeltest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

type Target struct {
	ID              string
	ProviderThread  string
	ConversationKey string
}

type File struct {
	Name, Kind string
	Data       []byte
}

// Attachment keeps an opaque receipt for the driver's Download method.
type Attachment struct {
	Kind    string
	Receipt any
}

type Message struct {
	ID, Text, ReplyTo string
	FromTested        bool
	Target            Target
	Attachments       []Attachment
	Card              bool
	Actions           []string
	Receipt           any
}

type Outgoing struct {
	Text, ReplyTo string
	File          *File
}

// Driver contains platform operations, never assertions. Send returns the actual
// sent Text, including any platform routing prefix. Messages returns real
// platform messages in delivery order, including messages read on earlier polls.
// Optional operations are required only by scenarios enabled in the profile.
type Driver struct {
	Name, Identity                  string
	Secret, SecretOption, SecretEnv string
	Options                         map[string]any
	Root, Topic, DM                 Target
	ProactiveTopic                  bool
	DisconnectKind                  string
	MatchesThread                   func(Target, string) bool
	Send                            func(context.Context, Target, Outgoing) (Message, error)
	Messages                        func(context.Context, Target) ([]Message, error)
	Download                        func(context.Context, Attachment) ([]byte, error)
	CreateTopic                     func(context.Context, string) (Target, error)
	Edit                            func(context.Context, Target, Message, string) error
	Interrupt                       func(context.Context, *bcnacceptance.RunningBCN) (func(), error)
	Click                           func(context.Context, Message, string) error
	Close                           func()
}

// Profile declares automated coverage, not the plugin's advertised features.
// Separate scenarios express levels such as topic inheritance/replies and card
// display/button interaction. Every omitted scenario needs a visible reason.
type Profile struct {
	Openings    []string          `json:"openings"`
	Scenarios   []string          `json:"scenarios"`
	Unavailable map[string]string `json:"unavailable"`
}

var Scenarios = []string{
	"reply", "long-message", "attachment-out", "attachment-file",
	"attachment-png", "attachment-jpeg", "topic-inheritance", "topic-reply",
	"edit", "dm", "conversation-key", "quote", "quote-backfill", "reconnect",
	"disconnect", "card-display", "card-action", "direct-secret",
}

func LoadProfile(path string) (Profile, error) {
	var p Profile
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	known, enabled := map[string]bool{}, map[string]bool{}
	for _, name := range Scenarios {
		known[name] = true
	}
	for _, name := range p.Scenarios {
		if !known[name] || enabled[name] {
			return p, fmt.Errorf("unknown or duplicate channel scenario %q", name)
		}
		enabled[name] = true
	}
	for name, reason := range p.Unavailable {
		if !known[name] || enabled[name] || reason == "" {
			return p, fmt.Errorf("invalid unavailable scenario %q", name)
		}
	}
	for _, name := range Scenarios {
		if !enabled[name] && p.Unavailable[name] == "" {
			return p, fmt.Errorf("scenario %q must be enabled or explain why it is unavailable", name)
		}
	}
	for _, pair := range [][2]string{{"quote", "quote-backfill"}, {"reconnect", "disconnect"}} {
		if enabled[pair[0]] && enabled[pair[1]] {
			return p, fmt.Errorf("choose one level of %s/%s", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"card-action", "card-display"}} {
		if enabled[pair[0]] && !enabled[pair[1]] {
			return p, fmt.Errorf("%s requires %s", pair[0], pair[1])
		}
	}
	if len(p.Openings) == 0 {
		return p, fmt.Errorf("at least one opening is required")
	}
	seen := map[string]bool{}
	for _, opening := range p.Openings {
		if (opening != "root" && opening != "topic") || seen[opening] {
			return p, fmt.Errorf("invalid opening %q", opening)
		}
		seen[opening] = true
	}
	if enabled["topic-inheritance"] && !seen["root"] {
		return p, fmt.Errorf("topic-inheritance requires a root opening")
	}
	return p, nil
}
