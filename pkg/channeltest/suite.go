package channeltest

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-bazaar/test-bazaar-plugin/fixtures"
	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

const waitTimeout = 240 * time.Second

// RequireEnv skips local invocations without credentials, but fails live CI.
func RequireEnv(t *testing.T, names ...string) []string {
	t.Helper()
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = strings.TrimSpace(os.Getenv(name))
		if values[i] == "" {
			if os.Getenv("BCN_REQUIRE_LIVE_E2E") == "1" {
				t.Fatalf("missing live E2E variable %s", name)
			}
			t.Skipf("live E2E variable %s is not configured", name)
		}
	}
	return values
}

// Run executes the declared common suite. The factory only initializes the real
// platform client; each opening has its own node home and driver state.
func Run(t *testing.T, profilePath string, factory func(*testing.T) Driver) {
	t.Helper()
	p, err := LoadProfile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	skip := bcnacceptance.ParseCSVSet(os.Getenv("BCN_SKIP_SCENARIOS"))
	for _, opening := range p.Openings {
		t.Run("opening="+opening, func(t *testing.T) {
			if skip[opening] || skip["opening="+opening] || (opening == "root" && (skip["group"] || skip["opening=group"])) {
				t.Skip("opening disabled by BCN_SKIP_SCENARIOS")
			}
			r := &suite{t: t, d: factory(t), p: p, opening: opening, skip: skip, enabled: map[string]bool{}}
			for _, name := range p.Scenarios {
				r.enabled[name] = true
			}
			r.run()
		})
	}
}

type suite struct {
	t                                      *testing.T
	d                                      Driver
	p                                      Profile
	opening                                string
	enabled, skip                          map[string]bool
	bin, home, agent, artifacts, workspace string
	tap                                    *bcnacceptance.AuditTap
	node                                   *bcnacceptance.RunningBCN
	target                                 Target
	groupTargets                           []Target
	attachment                             []byte
	rootMarker                             string
	cardMarker                             string
}

func (r *suite) check(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}
func marker() string                                     { return "e2e-" + bcnacceptance.RandomHex(6) }
func object(m map[string]any, key string) map[string]any { v, _ := m[key].(map[string]any); return v }

func (r *suite) step(name string, fn func()) {
	parent := r.t
	ok := parent.Run(name, func(t *testing.T) {
		if !r.enabled[name] {
			t.Skip(r.p.Unavailable[name])
		}
		if r.skip[name] {
			t.Skip("disabled by BCN_SKIP_SCENARIOS")
		}
		r.t = t
		defer func() { r.t = parent }()
		fn()
	})
	if !ok {
		parent.FailNow()
	}
}

func (r *suite) run() {
	for _, name := range Scenarios {
		if !r.enabled[name] {
			r.t.Logf("[UNAVAILABLE] %s: %s", name, r.p.Unavailable[name])
		} else if r.skip[name] {
			r.t.Logf("[SKIP] %s: BCN_SKIP_SCENARIOS", name)
		} else {
			r.t.Logf("[ENABLED] %s", name)
		}
	}
	var err error
	r.bin, err = bcnacceptance.ResolveBCNBin("")
	r.check(err)
	pluginDir := os.Getenv("BCN_CHANNEL_PLUGIN_DIR")
	if pluginDir == "" {
		pluginDir = ".."
	}
	fixtureDir := os.Getenv("BCN_FIXTURE_HARNESS_DIR")
	if fixtureDir == "" {
		r.t.Fatal("BCN_FIXTURE_HARNESS_DIR is required; run the shared channel Action")
	}
	r.artifacts, err = bcnacceptance.ArtifactDir("", r.d.Name)
	r.check(err)
	r.artifacts = filepath.Join(r.artifacts, r.opening)
	r.check(os.MkdirAll(r.artifacts, 0o700))
	tmp := r.t.TempDir()
	r.home, r.agent = filepath.Join(tmp, "home"), r.d.Name+"-test"
	r.workspace = filepath.Join(bcnacceptance.DataDir(r.home), "workspaces", r.agent)
	auditTapDir, err := resolveAuditTapDir(tmp, fixtureDir)
	r.check(err)
	for _, pkg := range []struct {
		name, source string
	}{
		{"plugin", pluginDir},
		{bcnacceptance.FixtureHarness, fixtureDir},
		{bcnacceptance.FixtureAuditTap, auditTapDir},
	} {
		zip := filepath.Join(tmp, pkg.name+".zip")
		_, err := bcnacceptance.PackagePluginDir(pkg.source, zip)
		r.check(err)
		_, err = bcnacceptance.InstallPluginZip(r.bin, r.home, zip)
		r.check(err)
	}
	r.attachment, err = os.ReadFile(filepath.Join(fixtureDir, "attachment.txt"))
	r.check(err)
	r.check(os.MkdirAll(r.workspace, 0o700))
	r.check(os.WriteFile(filepath.Join(r.workspace, "attachment.txt"), r.attachment, 0o600))
	r.tap, err = bcnacceptance.NewAuditTap()
	r.check(err)
	r.t.Cleanup(func() {
		if r.node != nil {
			r.node.DumpEventsToFile(filepath.Join(r.artifacts, "audit-final.jsonl"))
			_ = r.node.Stop()
		}
		if r.tap != nil {
			_ = r.tap.Close()
		}
		if r.d.Close != nil {
			r.d.Close()
		}
	})
	r.rootMarker = marker()
	r.start(false, "env")
	r.target = r.d.Root
	if r.opening == "topic" {
		r.target = r.d.Topic
	}
	if r.target.ID == "" {
		r.t.Fatalf("driver has no %s opening target", r.opening)
	}
	r.send(r.target, Outgoing{Text: r.rootMarker + " open"})
	ev := r.persisted(r.target, 0)
	if review := object(ev.Payload, "metadata")["review"]; review != "pending" {
		r.t.Fatalf("opening review = %v, want pending", review)
	}
	if r.opening == "topic" {
		r.persisted(r.d.Root, 0)
	}
	_, err = bcnacceptance.RunBCN(r.bin, r.home, nil, "agent", "review", "approve", ev.Str("thread_id"))
	r.check(err)
	if r.d.ProactiveTopic {
		r.send(r.d.Root, Outgoing{Text: "Open acceptance conversation " + bcnacceptance.RandomHex(6)})
		post := r.wait(r.d.Root, func(m Message) bool { return m.Text == r.rootMarker+" post" })
		r.target = post.Target
		if r.target.ID == r.d.Root.ID {
			r.t.Fatal("proactive post did not produce a child conversation")
		}
	}
	r.step("reply", func() { r.reply(r.target) })
	topic := r.d.Topic
	r.step("topic-inheritance", func() {
		if r.opening == "topic" {
			r.t.Skip("parent approval inheritance is exercised by the root opening")
		}
		if r.d.CreateTopic == nil {
			r.t.Fatal("topic-inheritance requires CreateTopic")
		}
		before := r.node.EventCount()
		var err error
		topic, err = r.d.CreateTopic(context.Background(), marker()+" root")
		r.check(err)
		ev := r.persisted(topic, before)
		if review := object(ev.Payload, "metadata")["review"]; review != "approved" {
			r.t.Fatalf("child review = %v, want inherited approved", review)
		}
	})
	r.step("topic-reply", func() {
		if topic.ID == "" {
			if r.d.CreateTopic == nil {
				r.t.Fatal("topic-reply requires Topic or CreateTopic")
			}
			before := r.node.EventCount()
			var err error
			topic, err = r.d.CreateTopic(context.Background(), marker()+" root")
			r.check(err)
			ev := r.persisted(topic, before)
			if review := object(ev.Payload, "metadata")["review"]; review != "approved" {
				r.t.Fatalf("child review = %v, want inherited approved", review)
			}
		}
		r.reply(topic)
	})
	// An existing topic remains the test conversation even for the root-first opening.
	if r.d.Topic.ID != "" {
		r.target = r.d.Topic
	}
	r.step("long-message", r.longMessage)
	r.step("attachment-out", func() { r.attachmentRoundTrip(nil) })
	for _, kind := range []string{"file", "png", "jpeg"} {
		r.step("attachment-"+kind, func() { f := fixtureFile(kind); r.attachmentRoundTrip(&f) })
	}
	r.step("edit", r.edit)
	r.step("dm", r.dm)
	r.step("conversation-key", r.conversationKey)
	for _, fault := range []string{"reconnect", "disconnect"} {
		r.step(fault, func() { r.connectionFault(fault) })
	}
	// Stop before creating the quoted parent: it cannot already be in this node's
	// database. The same restart also verifies direct credentials.
	r.stop("env")
	var original Message
	quoteText := marker() + " offline original"
	if (r.enabled["quote"] && !r.skip["quote"]) || (r.enabled["quote-backfill"] && !r.skip["quote-backfill"]) {
		original = r.send(r.target, Outgoing{Text: quoteText})
		if !strings.Contains(original.Text, quoteText) {
			r.t.Fatal("quote parent receipt does not contain the sent text")
		}
		// The platform driver may add a routing mention to the sent body.
		// Quoting must reproduce the actual parent, including that prefix.
		quoteText = original.Text
	}
	r.start(r.enabled["direct-secret"] && !r.skip["direct-secret"], "restart")
	r.step("direct-secret", func() { r.reply(r.target) })
	for _, name := range []string{"quote", "quote-backfill"} {
		r.step(name, func() { r.quote(original, quoteText, name == "quote-backfill") })
	}
	var card *Message
	requestCard := func() Message {
		if card == nil {
			m := r.requestCard()
			card = &m
		}
		return *card
	}
	r.step("card-display", func() {
		if len(requestCard().Actions) < 2 {
			r.t.Fatal("approval card must expose approve and deny actions")
		}
	})
	r.step("card-action", func() {
		if r.d.Click == nil {
			r.t.Fatal("card-action requires a real platform Click operation")
		}
		m := requestCard()
		r.check(r.d.Click(context.Background(), m, "approved"))
		r.wait(r.target, func(reply Message) bool { return reply.Text == r.cardMarker+" approved" })
	})
	r.stop("restart")
}

func (r *suite) start(direct bool, label string) {
	opts := map[string]any{}
	for k, v := range r.d.Options {
		opts[k] = v
	}
	env := map[string]string{}
	if direct {
		opts[r.d.SecretOption] = r.d.Secret
	} else {
		opts[r.d.SecretOption+"_env"] = r.d.SecretEnv
		env[r.d.SecretEnv] = r.d.Secret
	}
	harness := map[string]any{}
	if r.d.ProactiveTopic && !direct {
		harness["root_post_marker"] = r.rootMarker
	}
	sandbox := "danger-full-access"
	if (r.enabled["card-display"] && !r.skip["card-display"]) || (r.enabled["card-action"] && !r.skip["card-action"]) {
		// Full access automatically approves requests before they reach a channel.
		sandbox = "workspace-write"
	}
	r.check(bcnacceptance.WriteNodeConfig(r.home, r.tap, bcnacceptance.NodeAgent{
		ID: r.agent, Name: "Channel Test", Mode: "dangerous_individual", Sandbox: sandbox,
		Channel: []map[string]any{bcnacceptance.Provider(r.d.Name, opts)},
		Harness: []map[string]any{bcnacceptance.Provider(bcnacceptance.FixtureHarness, harness)},
	}))
	var err error
	r.node, err = bcnacceptance.StartBCNNode(r.bin, r.home, env, filepath.Join(r.artifacts, "node-"+label+".log"), r.tap)
	r.check(err)
	ev := r.event(0, func(ev bcnacceptance.AuditEvent) bool { return ev.Name == "channel.connection.connected" })
	id := fmt.Sprint(object(ev.Payload, "identity")["id"])
	if id == "" || id == "<nil>" || (r.d.Identity != "" && id != r.d.Identity) {
		r.t.Fatalf("connected identity %q does not match %q", id, r.d.Identity)
	}
}

func (r *suite) stop(label string) {
	r.node.DumpEventsToFile(filepath.Join(r.artifacts, "audit-"+label+".jsonl"))
	r.check(r.node.Stop())
	if r.d.Secret != "" && strings.Contains(r.node.LogText(), r.d.Secret) {
		r.t.Fatalf("credential leaked in %s node log", label)
	}
	r.node = nil
}

func (r *suite) event(after int, match func(bcnacceptance.AuditEvent) bool) bcnacceptance.AuditEvent {
	r.t.Helper()
	ev, err := r.node.WaitEvent(waitTimeout, after, match)
	if err != nil {
		r.t.Fatalf("wait for audit event: %v\n%s", err, r.node.LogText())
	}
	return ev
}

func (r *suite) isDM(target Target) bool {
	return r.d.DM.ID != "" && target.ID == r.d.DM.ID
}

func (r *suite) recordGroupTarget(target Target) {
	if target.ID == "" || r.isDM(target) {
		return
	}
	for i := range r.groupTargets {
		if r.groupTargets[i].ID == target.ID {
			if r.groupTargets[i].ConversationKey == "" && target.ConversationKey != "" {
				r.groupTargets[i].ConversationKey = target.ConversationKey
			}
			if r.groupTargets[i].ProviderThread == "" && target.ProviderThread != "" {
				r.groupTargets[i].ProviderThread = target.ProviderThread
			}
			return
		}
	}
	r.groupTargets = append(r.groupTargets, target)
}

func (r *suite) matchesThread(target Target, provider string) bool {
	if r.d.MatchesThread != nil {
		return r.d.MatchesThread(target, provider)
	}
	return provider == target.ProviderThread
}

func (r *suite) persisted(target Target, after int) bcnacceptance.AuditEvent {
	ev := r.event(after, func(ev bcnacceptance.AuditEvent) bool {
		if ev.Name != "channel.inbound.persisted" {
			return false
		}
		return r.matchesThread(target, fmt.Sprint(object(ev.Payload, "correlation")["provider_thread_id"]))
	})
	r.recordGroupTarget(target)
	return ev
}

func (r *suite) send(target Target, outgoing Outgoing) Message {
	r.t.Helper()
	m, err := r.d.Send(context.Background(), target, outgoing)
	r.check(err)
	if m.ID == "" {
		r.t.Fatal("platform send returned no message ID")
	}
	return m
}

func (r *suite) wait(target Target, match func(Message) bool) Message {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	var lastErr error
	for ctx.Err() == nil {
		messages, err := r.d.Messages(ctx, target)
		lastErr = err
		if err == nil {
			for _, m := range messages {
				if m.FromTested && match(m) {
					return m
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	r.t.Fatalf("waiting for platform message in %s: %v\n%s", target.ID, lastErr, r.node.LogText())
	return Message{}
}

func (r *suite) reply(target Target) {
	text := marker() + " reply"
	asked := r.send(target, Outgoing{Text: text})
	answer := r.wait(target, func(m Message) bool { return m.Text == text })
	if answer.ReplyTo != asked.ID {
		r.t.Fatalf("reply parent %q, want %q", answer.ReplyTo, asked.ID)
	}
	r.recordGroupTarget(target)
}

func (r *suite) longMessage() {
	mark := marker()
	r.send(r.target, Outgoing{Text: mark + " long"})
	r.wait(r.target, func(m Message) bool { return strings.Contains(m.Text, "END "+mark+" 80") })
	messages, err := r.d.Messages(context.Background(), r.target)
	r.check(err)
	pattern := regexp.MustCompile(regexp.QuoteMeta(mark) + `-(\d{4})`)
	parts, sections := 0, []int{}
	for _, m := range messages {
		if !m.FromTested || !strings.Contains(m.Text, mark) {
			continue
		}
		parts++
		for _, match := range pattern.FindAllStringSubmatch(m.Text, -1) {
			n, _ := strconv.Atoi(match[1])
			sections = append(sections, n)
		}
	}
	if parts < 2 || len(sections) != 80 {
		r.t.Fatalf("long message: got %d parts and %d/80 sections", parts, len(sections))
	}
	for i, n := range sections {
		if n != i+1 {
			r.t.Fatalf("section %d is %d: missing, duplicated or out of order", i+1, n)
		}
	}
}

func fixtureFile(kind string) File {
	seed := make([]byte, 4096)
	_, _ = rand.Read(seed)
	f := File{Name: marker() + ".bin", Kind: "file", Data: seed}
	if kind == "file" {
		return f
	}
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			i := (x*3 + y) % len(seed)
			img.SetNRGBA(x, y, color.NRGBA{R: seed[i], G: seed[(i+1)%len(seed)], B: seed[(i+2)%len(seed)], A: 255})
		}
	}
	var buf bytes.Buffer
	if kind == "png" {
		_ = png.Encode(&buf, img)
	} else {
		_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	}
	f.Name, f.Kind, f.Data = marker()+"."+kind, "image", buf.Bytes()
	return f
}

func (r *suite) attachmentRoundTrip(file *File) {
	if r.d.Download == nil {
		r.t.Fatal("attachment scenario requires Download")
	}
	before, err := r.d.Messages(context.Background(), r.target)
	r.check(err)
	seen := map[string]bool{}
	for _, m := range before {
		seen[m.ID] = true
	}
	existing := map[string]bool{}
	attDir := filepath.Join(r.workspace, "attachments")
	entries, _ := os.ReadDir(attDir)
	for _, e := range entries {
		existing[e.Name()] = true
	}
	want, action, kind := r.attachment, "attach", "file"
	if file != nil {
		want, action, kind = file.Data, "echo", file.Kind
	}
	r.send(r.target, Outgoing{Text: marker() + " " + action, File: file})
	answer := r.wait(r.target, func(m Message) bool {
		return !seen[m.ID] && len(m.Attachments) > 0 && m.Attachments[0].Kind == kind
	})
	if len(answer.Attachments) != 1 {
		r.t.Fatalf("received %d attachments, want 1", len(answer.Attachments))
	}
	data, err := r.d.Download(context.Background(), answer.Attachments[0])
	r.check(err)
	if file == nil || !strings.HasSuffix(file.Name, ".jpeg") {
		if !bytes.Equal(data, want) {
			r.t.Fatal("attachment bytes changed during round trip")
		}
		return
	}
	if http.DetectContentType(data) != "image/jpeg" {
		r.t.Fatal("JPEG echo has incorrect MIME type")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	r.check(err)
	if cfg.Width != 32 || cfg.Height != 32 {
		r.t.Fatalf("JPEG dimensions %dx%d, want 32x32", cfg.Width, cfg.Height)
	}
	entries, err = os.ReadDir(attDir)
	r.check(err)
	for _, e := range entries {
		if existing[e.Name()] {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".jpg" && ext != ".jpeg" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(attDir, e.Name()))
		r.check(err)
		if http.DetectContentType(data) == "image/jpeg" {
			return
		}
	}
	r.t.Fatal("no newly materialized JPEG with .jpg/.jpeg suffix")
}

func (r *suite) edit() {
	if r.d.Edit == nil {
		r.t.Fatal("edit scenario requires Edit")
	}
	mark := marker()
	draft := r.send(r.target, Outgoing{Text: mark + " draft"})
	// Ensure the original is persisted before sending the edit.
	r.event(0, func(ev bcnacceptance.AuditEvent) bool {
		return ev.Name == "channel.inbound.persisted" && strings.Contains(fmt.Sprint(object(ev.Payload, "metadata")["text"]), mark+" draft")
	})
	r.check(r.d.Edit(context.Background(), r.target, draft, mark+" edited"))
	answer := r.wait(r.target, func(m Message) bool { return m.Text == mark+" edited" })
	if answer.ReplyTo != draft.ID {
		r.t.Fatalf("edit reply parent %q, want %q", answer.ReplyTo, draft.ID)
	}
}

func (r *suite) dm() {
	if r.d.DM.ID == "" {
		r.t.Fatal("dm scenario requires a DM target")
	}
	text := marker() + " dm"
	r.send(r.target, Outgoing{Text: text})
	r.wait(r.d.DM, func(m Message) bool { return m.Text == text })
	r.reply(r.d.DM)
}

func (r *suite) conversationKey() {
	convs, err := r.fetchConversations()
	r.check(err)
	err = verifyConversationKeys(
		r.groupTargets,
		r.enabled["dm"] && !r.skip["dm"],
		r.matchesThread,
		convs,
		r.fetchConversation,
	)
	r.check(err)
}

func (r *suite) fetchConversations() ([]map[string]any, error) {
	var all []map[string]any
	seen := map[string]bool{}
	for _, review := range []string{"approved", "pending"} {
		raw, err := r.node.Remote("conversation", "conversations", r.agent, review, 0, 50)
		if err != nil {
			return nil, fmt.Errorf("conversation.conversations(%s): %w", review, err)
		}
		page, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("conversation.conversations(%s): unexpected result %T", review, raw)
		}
		items, ok := page["conversations"].([]any)
		if !ok {
			return nil, fmt.Errorf("conversation.conversations(%s): missing conversations list", review)
		}
		for _, entry := range items {
			conv, ok := entry.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("conversation.conversations(%s): unexpected item %T", review, entry)
			}
			tid, _ := conv["thread_id"].(string)
			if tid == "" {
				return nil, fmt.Errorf("conversation.conversations(%s): item missing thread_id", review)
			}
			if !seen[tid] {
				seen[tid] = true
				all = append(all, conv)
			}
		}
	}
	return all, nil
}

func (r *suite) fetchConversation(threadID string) (map[string]any, error) {
	raw, err := r.node.Remote("conversation", "conversation", r.agent, threadID)
	if err != nil {
		return nil, fmt.Errorf("conversation.conversation(%s): %w", threadID, err)
	}
	detail, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("conversation.conversation(%s): unexpected result %T", threadID, raw)
	}
	conv, ok := detail["conversation"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("conversation.conversation(%s): missing conversation object", threadID)
	}
	return conv, nil
}

func verifyConversationKeys(
	targets []Target,
	expectDM bool,
	matches func(Target, string) bool,
	convs []map[string]any,
	fetchDetail func(string) (map[string]any, error),
) error {
	if len(targets) == 0 {
		return fmt.Errorf("conversation-key scenario has no recorded group targets")
	}
	for _, target := range targets {
		if target.ConversationKey == "" {
			return fmt.Errorf("conversation-key scenario requires Target.ConversationKey for target %q", target.ID)
		}
		var matched map[string]any
		for _, conv := range convs {
			provider, _ := conv["provider_thread_id"].(string)
			if !matches(target, provider) {
				continue
			}
			if matched != nil {
				return fmt.Errorf("target %q matched multiple conversations", target.ID)
			}
			matched = conv
		}
		if matched == nil {
			providers := make([]string, 0, len(convs))
			for _, conv := range convs {
				providers = append(providers, fmt.Sprintf("%v(%v)", conv["provider_thread_id"], conv["kind"]))
			}
			return fmt.Errorf("target %q not found in conversation.conversations (have %v)", target.ID, providers)
		}
		if kind, _ := matched["kind"].(string); kind != "group" {
			return fmt.Errorf("target %q conversation kind = %q, want group", target.ID, kind)
		}
		if got, ok := matched["conversation_key"].(string); !ok || got != target.ConversationKey {
			return fmt.Errorf("target %q page conversation_key = %#v, want %q", target.ID, matched["conversation_key"], target.ConversationKey)
		}
		tid, _ := matched["thread_id"].(string)
		detail, err := fetchDetail(tid)
		if err != nil {
			return err
		}
		if got, ok := detail["conversation_key"].(string); !ok || got != target.ConversationKey {
			return fmt.Errorf("target %q detail conversation_key = %#v, want %q", target.ID, detail["conversation_key"], target.ConversationKey)
		}
	}
	dmCount := 0
	for _, conv := range convs {
		if kind, _ := conv["kind"].(string); kind != "dm" {
			continue
		}
		dmCount++
		tid, _ := conv["thread_id"].(string)
		if conv["conversation_key"] != nil {
			return fmt.Errorf("dm %q page conversation_key = %#v, want nil", tid, conv["conversation_key"])
		}
		detail, err := fetchDetail(tid)
		if err != nil {
			return err
		}
		if detail["conversation_key"] != nil {
			return fmt.Errorf("dm %q detail conversation_key = %#v, want nil", tid, detail["conversation_key"])
		}
	}
	if expectDM && dmCount == 0 {
		return fmt.Errorf("conversation-key scenario expected at least one DM conversation")
	}
	return nil
}

func (r *suite) quote(original Message, text string, backfill bool) {
	before := r.node.EventCount()
	r.send(r.target, Outgoing{Text: marker() + " quote", ReplyTo: original.ID})
	if backfill {
		r.event(before, func(ev bcnacceptance.AuditEvent) bool {
			return ev.Name == "channel.received" && ev.Payload["notifies_runtime"] == false && strings.Contains(fmt.Sprint(ev.Payload["body"]), text)
		})
		r.event(0, func(ev bcnacceptance.AuditEvent) bool {
			return ev.Name == "channel.inbound.persisted" && strings.Contains(fmt.Sprint(object(ev.Payload, "metadata")["text"]), text)
		})
	}
	r.wait(r.target, func(m Message) bool { return m.Text == text })
}

func (r *suite) connectionFault(kind string) {
	if r.d.Interrupt == nil {
		r.t.Fatal("connection scenario requires Interrupt")
	}
	before := r.node.EventCount()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	var failure bcnacceptance.AuditEvent
	failedAt := 0
	for failedAt == 0 && ctx.Err() == nil {
		cleanup, err := r.d.Interrupt(ctx, r.node)
		r.check(err)
		if cleanup != nil {
			defer cleanup()
		}
		// Allow asynchronous disconnect delivery without repeatedly taking over.
		ev, err := r.node.WaitEvent(15*time.Second, before, func(ev bcnacceptance.AuditEvent) bool { return ev.Name == "channel.connection.failed" })
		if err == nil {
			failure = ev
			for i, event := range r.node.EventsSince(before) {
				if event.Name == "channel.connection.failed" {
					failedAt = before + i + 1
					break
				}
			}
		}
	}
	if failedAt == 0 {
		r.t.Fatal("connection interruption produced no failure event")
	}
	errorKind, _ := failure.Error["kind"].(string)
	if strings.TrimSpace(errorKind) == "" {
		r.t.Fatal("connection failure lacks error.kind")
	}
	if kind == "disconnect" {
		if failure.Payload["retry_in_ms"] != nil {
			r.t.Fatal("terminal disconnect unexpectedly scheduled a retry")
		}
		if r.d.DisconnectKind != "" && failure.Error["kind"] != r.d.DisconnectKind {
			r.t.Fatalf("disconnect kind %v, want %s", failure.Error["kind"], r.d.DisconnectKind)
		}
		return
	}
	if retry, _ := failure.Payload["retry_in_ms"].(float64); retry <= 0 {
		r.t.Fatal("recoverable disconnect has no positive retry delay")
	}
	r.event(failedAt, func(ev bcnacceptance.AuditEvent) bool { return ev.Name == "channel.connection.connected" })
	r.reply(r.target)
}

func (r *suite) requestCard() Message {
	mark := marker()
	r.send(r.target, Outgoing{Text: mark + " approval"})
	card := r.wait(r.target, func(m Message) bool { return m.Card && strings.Contains(m.Text, mark) })
	r.cardMarker = mark
	return card
}

func resolveAuditTapDir(tmp, fixtureDir string) (string, error) {
	if dir := strings.TrimSpace(os.Getenv("BCN_FIXTURE_AUDIT_TAP_DIR")); dir != "" {
		return dir, nil
	}
	if fixtureDir != "" {
		sibling := filepath.Join(filepath.Dir(filepath.Clean(fixtureDir)), "starlink")
		if info, err := os.Stat(filepath.Join(sibling, "plugin.toml")); err == nil && !info.IsDir() {
			return sibling, nil
		}
	}
	dst := filepath.Join(tmp, bcnacceptance.FixtureAuditTap)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return "", fmt.Errorf("create embedded audit tap dir: %w", err)
	}
	err := fs.WalkDir(fixtures.FS, "starlink", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "starlink" {
			return nil
		}
		rel := strings.TrimPrefix(p, "starlink/")
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		raw, err := fixtures.FS.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o600)
	})
	if err != nil {
		return "", fmt.Errorf("extract embedded audit tap fixture: %w", err)
	}
	return dst, nil
}
