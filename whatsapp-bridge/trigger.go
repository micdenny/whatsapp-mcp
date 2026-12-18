package main

// Trigger: start a headless Claude Code run when a watched chat mentions one of
// a set of keywords, and send its answer back to that chat.
//
// The bridge already receives every message in push, so the trigger costs no
// polling. It is configured by store/triggers.json; without that file it does
// nothing. The file is re-read whenever it changes, so keywords and roles can be
// edited without restarting the bridge.
//
// Several devices linked to the same WhatsApp number all receive every message.
// To answer once, one bridge runs as "primary" and answers at once, and any
// other runs as "fallback": it waits, and answers only if no reply carrying the
// reply prefix has reached the chat since the triggering message (the primary's
// reply arrives on every linked device as a message from me).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// triggerConfigPath is where the bridge looks for the trigger configuration.
const triggerConfigPath = "store/triggers.json"

// NoReplyMarker is what the Claude run prints when the message was not meant for it.
const NoReplyMarker = "NO_REPLY"

const (
	RolePrimary  = "primary"
	RoleFallback = "fallback"
	RoleOff      = "off"
)

// TriggerRule watches one chat.
type TriggerRule struct {
	ChatJID     string   `json:"chat_jid"`
	ContactName string   `json:"contact_name"`
	Keywords    []string `json:"keywords"`
	Workdir     string   `json:"workdir"`
	PromptFile  string   `json:"prompt_file"`

	keywordRe *regexp.Regexp
}

// TriggerConfig is the content of store/triggers.json.
type TriggerConfig struct {
	Role                 string        `json:"role"`
	OwnerName            string        `json:"owner_name"`
	ReplyPrefix          string        `json:"reply_prefix"`
	DebounceSeconds      int           `json:"debounce_seconds"`
	MaxDebounceSeconds   int           `json:"max_debounce_seconds"`
	FallbackDelaySeconds int           `json:"fallback_delay_seconds"`
	MaxAgeSeconds        int           `json:"max_age_seconds"`
	TimeoutSeconds       int           `json:"timeout_seconds"`
	ContextMessages      int           `json:"context_messages"`
	ClaudePath           string        `json:"claude_path"`
	ClaudeArgs           []string      `json:"claude_args"`
	Rules                []TriggerRule `json:"rules"`
}

// DefaultClaudeArgs runs Claude Code headless with read-only tools and no MCP
// servers, so the run cannot send messages or change anything by itself: only
// the bridge sends, and only to the chat that triggered the run.
var DefaultClaudeArgs = []string{
	"-p",
	"--output-format", "text",
	"--tools", "Read,Grep,Glob,WebSearch",
	"--allowedTools", "Read,Grep,Glob,WebSearch",
	"--strict-mcp-config",
	"--no-session-persistence",
}

// ParseTriggerConfig reads and validates a configuration, filling in defaults.
func ParseTriggerConfig(data []byte) (*TriggerConfig, error) {
	var cfg TriggerConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if cfg.Role == "" {
		cfg.Role = RolePrimary
	}
	switch cfg.Role {
	case RolePrimary, RoleFallback, RoleOff:
	default:
		return nil, fmt.Errorf("role must be %q, %q or %q, not %q", RolePrimary, RoleFallback, RoleOff, cfg.Role)
	}
	if cfg.OwnerName == "" {
		cfg.OwnerName = "Me"
	}
	if strings.TrimSpace(cfg.ReplyPrefix) == "" {
		return nil, errors.New("reply_prefix is required: it keeps the trigger from answering its own replies")
	}
	setDefault := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	setDefault(&cfg.DebounceSeconds, 10)
	setDefault(&cfg.MaxDebounceSeconds, 60)
	setDefault(&cfg.FallbackDelaySeconds, 420)
	setDefault(&cfg.MaxAgeSeconds, 120)
	setDefault(&cfg.TimeoutSeconds, 300)
	setDefault(&cfg.ContextMessages, 30)
	if cfg.ClaudePath == "" {
		cfg.ClaudePath = "claude"
	}
	if len(cfg.ClaudeArgs) == 0 {
		cfg.ClaudeArgs = DefaultClaudeArgs
	}
	for i := range cfg.Rules {
		r := &cfg.Rules[i]
		if r.ChatJID == "" || r.Workdir == "" || r.PromptFile == "" {
			return nil, fmt.Errorf("rule %d: chat_jid, workdir and prompt_file are required", i)
		}
		if len(r.Keywords) == 0 {
			return nil, fmt.Errorf("rule %d: at least one keyword is required", i)
		}
		if r.ContactName == "" {
			r.ContactName = "Contact"
		}
		r.keywordRe = keywordRegexp(r.Keywords)
	}
	return &cfg, nil
}

// keywordRegexp matches any keyword as a whole word, ignoring case, so that
// "Claudio," matches but "Claudiocane" does not.
func keywordRegexp(keywords []string) *regexp.Regexp {
	quoted := make([]string, 0, len(keywords))
	for _, k := range keywords {
		if k = strings.TrimSpace(k); k != "" {
			quoted = append(quoted, regexp.QuoteMeta(k))
		}
	}
	// Longest first, so the alternation prefers the most specific keyword.
	sort.Slice(quoted, func(i, j int) bool { return len(quoted[i]) > len(quoted[j]) })
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:` + strings.Join(quoted, "|") + `)(?:$|[^\p{L}\p{N}_])`)
}

// RuleFor returns the rule watching a chat, or nil.
func (cfg *TriggerConfig) RuleFor(chatJID string) *TriggerRule {
	for i := range cfg.Rules {
		if cfg.Rules[i].ChatJID == chatJID {
			return &cfg.Rules[i]
		}
	}
	return nil
}

// IsReply reports whether a message is a reply the trigger sent.
func (cfg *TriggerConfig) IsReply(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), strings.TrimSpace(cfg.ReplyPrefix))
}

// Mentions reports whether a message should start a run: it names a keyword,
// is not one of our own replies, and is recent (WhatsApp delivers the messages
// missed while offline as new events after a reconnect).
func (cfg *TriggerConfig) Mentions(rule *TriggerRule, content string, sent, now time.Time) bool {
	if cfg.IsReply(content) {
		return false
	}
	if now.Sub(sent) > time.Duration(cfg.MaxAgeSeconds)*time.Second {
		return false
	}
	return rule.keywordRe.MatchString(content)
}

// ParseReply turns the output of a run into the text to send, or "" when the
// run decided the message was not meant for it.
func ParseReply(output string) string {
	text := strings.TrimSpace(output)
	if text == "" || strings.HasPrefix(strings.ToUpper(text), NoReplyMarker) {
		return ""
	}
	return text
}

// TranscriptLine renders one stored message for the prompt.
func TranscriptLine(cfg *TriggerConfig, rule *TriggerRule, m Message) string {
	who := rule.ContactName
	if m.IsFromMe {
		who = cfg.OwnerName
		if cfg.IsReply(m.Content) {
			who = "Claude (you)"
		}
	}
	text := m.Content
	if m.MediaType != "" {
		media := "[" + m.MediaType
		if m.Filename != "" {
			media += " " + m.Filename
		}
		media += "]"
		text = strings.TrimSpace(media + " " + text)
	}
	return fmt.Sprintf("[%s] %s: %s", m.Time.Local().Format("02/01 15:04"), who, text)
}

// BuildPrompt joins the instructions with the recent conversation. messages are
// in chronological order; the ones at or after since are the new ones.
func BuildPrompt(cfg *TriggerConfig, rule *TriggerRule, instructions string, messages []Message, since time.Time) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(instructions))
	b.WriteString("\n\n---\n\n")
	fmt.Fprintf(&b, "WhatsApp chat between %s and %s. Your trigger words: %s.\n",
		cfg.OwnerName, rule.ContactName, strings.Join(rule.Keywords, ", "))
	fmt.Fprintf(&b, "Messages marked with >> arrived since the one that triggered you (%s).\n\n",
		since.Local().Format("02/01 15:04:05"))
	for _, m := range messages {
		marker := "   "
		if !m.Time.Before(since) {
			marker = ">> "
		}
		b.WriteString(marker)
		b.WriteString(TranscriptLine(cfg, rule, m))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\nReply with the WhatsApp message to send to %s, or exactly %s.\n", rule.ContactName, NoReplyMarker)
	return b.String()
}

// RunClaude runs Claude Code in the rule's working folder with the prompt on stdin.
func RunClaude(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
	cmd := exec.CommandContext(ctx, cfg.ClaudePath, cfg.ClaudeArgs...)
	cmd.Dir = rule.Workdir
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

type pendingRun struct {
	timer *time.Timer
	first time.Time // when the first triggering message arrived here
	since time.Time // timestamp of the first triggering message
}

// Trigger watches incoming messages and runs Claude when a rule matches.
type Trigger struct {
	path   string
	store  *MessageStore
	send   func(chatJID, text string) error
	runner func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error)
	logf   func(format string, args ...interface{})
	now    func() time.Time
	sleep  func(time.Duration)

	mu      sync.Mutex
	cfg     *TriggerConfig
	modTime time.Time
	seen    map[string]time.Time
	pending map[string]*pendingRun
	running map[string]*sync.Mutex
}

// NewTrigger creates a trigger reading its configuration from path.
func NewTrigger(path string, store *MessageStore, send func(chatJID, text string) error, logf func(string, ...interface{})) *Trigger {
	return &Trigger{
		path:    path,
		store:   store,
		send:    send,
		runner:  RunClaude,
		logf:    logf,
		now:     time.Now,
		sleep:   time.Sleep,
		seen:    map[string]time.Time{},
		pending: map[string]*pendingRun{},
		running: map[string]*sync.Mutex{},
	}
}

// config returns the current configuration, re-reading the file when it
// changed. A broken file is logged and the last good configuration kept.
func (t *Trigger) config() *TriggerConfig {
	info, err := os.Stat(t.path)
	if err != nil {
		if t.cfg != nil {
			t.logf("Trigger: %s is gone, trigger disabled", t.path)
		}
		t.cfg, t.modTime = nil, time.Time{}
		return nil
	}
	if t.cfg != nil && info.ModTime().Equal(t.modTime) {
		return t.cfg
	}
	t.modTime = info.ModTime()
	data, err := os.ReadFile(t.path)
	if err == nil {
		var cfg *TriggerConfig
		if cfg, err = ParseTriggerConfig(data); err == nil {
			t.cfg = cfg
			t.logf("Trigger: loaded %s (role %s, %d rule(s))", t.path, cfg.Role, len(cfg.Rules))
			return t.cfg
		}
	}
	t.logf("Trigger: cannot use %s: %v", t.path, err)
	return t.cfg
}

// OnMessage is called for every message the bridge stored.
func (t *Trigger) OnMessage(chatJID, messageID, content string, sent time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	cfg := t.config()
	if cfg == nil || cfg.Role == RoleOff {
		return
	}
	rule := cfg.RuleFor(chatJID)
	if rule == nil {
		return
	}
	now := t.now()

	// Wait for a burst of messages to end before answering: any message in the
	// chat pushes a pending run back, up to max_debounce_seconds.
	if p, ok := t.pending[chatJID]; ok {
		if now.Sub(p.first) < time.Duration(cfg.MaxDebounceSeconds)*time.Second {
			p.timer.Reset(time.Duration(cfg.DebounceSeconds) * time.Second)
		}
		return
	}

	key := chatJID + "/" + messageID
	if _, done := t.seen[key]; done || !cfg.Mentions(rule, content, sent, now) {
		return
	}
	t.seen[key] = now
	for k, at := range t.seen {
		if now.Sub(at) > time.Hour {
			delete(t.seen, k)
		}
	}

	t.logf("Trigger: message %s in %s mentions a keyword, answering in %ds", messageID, chatJID, cfg.DebounceSeconds)
	p := &pendingRun{first: now, since: sent}
	p.timer = time.AfterFunc(time.Duration(cfg.DebounceSeconds)*time.Second, func() {
		t.mu.Lock()
		delete(t.pending, chatJID)
		t.mu.Unlock()
		t.execute(chatJID, p.since)
	})
	t.pending[chatJID] = p
}

// chatLock serialises the runs of one chat.
func (t *Trigger) chatLock(chatJID string) *sync.Mutex {
	t.mu.Lock()
	defer t.mu.Unlock()
	l, ok := t.running[chatJID]
	if !ok {
		l = &sync.Mutex{}
		t.running[chatJID] = l
	}
	return l
}

func (t *Trigger) execute(chatJID string, since time.Time) {
	lock := t.chatLock(chatJID)
	lock.Lock()
	defer lock.Unlock()

	t.mu.Lock()
	cfg := t.config()
	t.mu.Unlock()
	if cfg == nil || cfg.Role == RoleOff {
		return
	}
	rule := cfg.RuleFor(chatJID)
	if rule == nil {
		return
	}

	if cfg.Role == RoleFallback {
		t.logf("Trigger: fallback, waiting %ds for the primary to answer in %s", cfg.FallbackDelaySeconds, chatJID)
		t.sleep(time.Duration(cfg.FallbackDelaySeconds) * time.Second)
		if t.answeredSince(cfg, chatJID, since) {
			t.logf("Trigger: the primary answered in %s, nothing to do", chatJID)
			return
		}
	}

	reply, err := t.ask(cfg, rule, since)
	if err != nil {
		t.logf("Trigger: Claude run for %s failed: %v", chatJID, err)
		return
	}
	if reply == "" {
		t.logf("Trigger: Claude decided the message in %s was not for it", chatJID)
		return
	}
	if cfg.Role == RoleFallback && t.answeredSince(cfg, chatJID, since) {
		t.logf("Trigger: the primary answered in %s while this run was going, dropping its reply", chatJID)
		return
	}
	text := strings.TrimSpace(cfg.ReplyPrefix) + " " + reply
	if err := t.send(chatJID, text); err != nil {
		t.logf("Trigger: sending the reply to %s failed: %v", chatJID, err)
		return
	}
	t.logf("Trigger: replied in %s (%d characters)", chatJID, len(reply))
}

// ask builds the prompt from the stored conversation and runs Claude.
func (t *Trigger) ask(cfg *TriggerConfig, rule *TriggerRule, since time.Time) (string, error) {
	instructions, err := os.ReadFile(rule.PromptFile)
	if err != nil {
		return "", fmt.Errorf("reading prompt file: %w", err)
	}
	recent, err := t.store.GetMessages(rule.ChatJID, cfg.ContextMessages)
	if err != nil {
		return "", fmt.Errorf("reading the conversation: %w", err)
	}
	// GetMessages returns the newest first.
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	prompt := BuildPrompt(cfg, rule, string(instructions), recent, since)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	out, err := t.runner(ctx, cfg, rule, prompt)
	if err != nil {
		return "", err
	}
	return ParseReply(out), nil
}

// answeredSince reports whether a reply of ours reached the chat at or after since.
func (t *Trigger) answeredSince(cfg *TriggerConfig, chatJID string, since time.Time) bool {
	recent, err := t.store.GetMessages(chatJID, 50)
	if err != nil {
		t.logf("Trigger: cannot read %s to look for a reply: %v", chatJID, err)
		return false
	}
	for _, m := range recent {
		if m.IsFromMe && cfg.IsReply(m.Content) && !m.Time.Before(since) {
			return true
		}
	}
	return false
}

// DryRun runs the configured rule for chatJID as if extra had just arrived from
// the contact, and prints the reply instead of sending it.
func (t *Trigger) DryRun(chatJID, extra string) error {
	cfg := t.config()
	if cfg == nil {
		return fmt.Errorf("no usable configuration in %s", t.path)
	}
	rule := cfg.RuleFor(chatJID)
	if rule == nil && chatJID == "" && len(cfg.Rules) > 0 {
		rule = &cfg.Rules[0]
	}
	if rule == nil {
		return fmt.Errorf("no rule for chat %q", chatJID)
	}
	now := t.now()
	fmt.Printf("Mentions a keyword: %v\n", cfg.Mentions(rule, extra, now, now))

	instructions, err := os.ReadFile(rule.PromptFile)
	if err != nil {
		return fmt.Errorf("reading prompt file: %w", err)
	}
	recent, err := t.store.GetMessages(rule.ChatJID, cfg.ContextMessages-1)
	if err != nil {
		return err
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	recent = append(recent, Message{Time: now, Content: extra})
	prompt := BuildPrompt(cfg, rule, string(instructions), recent, now)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	start := time.Now()
	out, err := t.runner(ctx, cfg, rule, prompt)
	if err != nil {
		return err
	}
	reply := ParseReply(out)
	fmt.Printf("Claude answered in %s\n", time.Since(start).Round(time.Second))
	if reply == "" {
		fmt.Println("Would not reply (" + NoReplyMarker + ").")
		return nil
	}
	fmt.Println("Would send:\n" + strings.TrimSpace(cfg.ReplyPrefix) + " " + reply)
	return nil
}
