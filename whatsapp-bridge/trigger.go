package main

// Trigger: start a headless Claude Code run when a watched chat needs an answer,
// and send that answer back to the chat.
//
// The bridge already receives every message in push, so the trigger costs no
// polling. It is configured by store/triggers.json; without that file it does
// nothing. The file is re-read whenever it changes, so keywords and roles can be
// edited without restarting the bridge.
//
// Two ways start a run:
//   - A message naming one of the rule's keywords starts it at once.
//   - Any other message from the contact opens a batch. Once the chat has been
//     silent for debounce_seconds, a small model (the classifier) reads the
//     batch with its context and says whether an open question is still waiting
//     for an answer; only then does the full run start. This needs the rule's
//     classifier_prompt_file; without it only keywords start a run.
//
// Keywords are matched on the message's own text: the text of a quoted message
// never reaches the trigger (see extractTextContent).
//
// Media: photos and documents in the conversation are downloaded and shown to
// the run as paths it can Read (the chat's media folder is added with
// --add-dir). A voice note is downloaded and transcribed by transcribe_url, an
// OpenAI-compatible /v1/audio/transcriptions endpoint such as faster-whisper in
// Docker; the transcript becomes the message's text, so keywords and the
// classifier see it like any other message.
//
// For followup_seconds after one of our replies, the contact's messages skip
// the classifier and go straight to the full run: a "yes" to a question the run
// asked carries no keyword and would not pass the filter.
//
// The run's output may end with directive lines the bridge acts on:
//   - "ATTACH: <path>" sends a file of the rule's workdir to the same chat;
//   - "TASK: <what to do>" starts a second run, with the rule's task_prompt_file
//     and task_args (which may allow writing), whose answer and ATTACH lines go
//     to the same chat. A task run cannot start another task.
//
// Several devices linked to the same WhatsApp number all receive every message.
// To answer once, one bridge runs as "primary" and answers at once, and any
// other runs as "fallback": it waits, and answers only if no reply carrying the
// reply prefix has reached the chat since the triggering message (the primary's
// reply arrives on every linked device as a message from me, and each bridge
// stores the replies it sends itself).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// triggerConfigPath is where the bridge looks for the trigger configuration.
const triggerConfigPath = "store/triggers.json"

// NoReplyMarker is what the Claude run prints when the message was not meant for it.
const NoReplyMarker = "NO_REPLY"

// ClassifierYes is the classifier's verdict when the batch needs an answer. It
// may reason first: the verdict is its last line, as "VERDICT: YES" or "YES".
const ClassifierYes = "YES"

// ClassifierVerdictLabel may precede the verdict on the classifier's last line.
const ClassifierVerdictLabel = "VERDICT:"

const (
	RolePrimary  = "primary"
	RoleFallback = "fallback"
	RoleOff      = "off"
)

// TriggerRule watches one chat.
type TriggerRule struct {
	ChatJID              string   `json:"chat_jid"`
	ContactName          string   `json:"contact_name"`
	Keywords             []string `json:"keywords"`
	Workdir              string   `json:"workdir"`
	PromptFile           string   `json:"prompt_file"`
	ClassifierPromptFile string   `json:"classifier_prompt_file"`
	TaskPromptFile       string   `json:"task_prompt_file"`
	TaskArgs             []string `json:"task_args"`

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
	FollowupSeconds      int           `json:"followup_seconds"`
	TaskTimeoutSeconds   int           `json:"task_timeout_seconds"`
	MaxAttachmentMB      int           `json:"max_attachment_mb"`
	TaskFailedText       string        `json:"task_failed_text"`
	WaitingReaction      string        `json:"waiting_reaction"`
	AckReaction          string        `json:"ack_reaction"`
	DoneReaction         string        `json:"done_reaction"`
	FailedReaction       string        `json:"failed_reaction"`
	WorkingText          string        `json:"working_text"`
	WorkingAfterSeconds  int           `json:"working_after_seconds"`
	TranscribeURL        string        `json:"transcribe_url"`
	TranscribeModel      string        `json:"transcribe_model"`
	TranscribeLanguage   string        `json:"transcribe_language"`
	TranscribeTimeoutSec int           `json:"transcribe_timeout_seconds"`
	ClaudePath           string        `json:"claude_path"`
	ClaudeArgs           []string      `json:"claude_args"`
	ClassifierArgs       []string      `json:"classifier_args"`
	Rules                []TriggerRule `json:"rules"`
}

// DefaultClaudeArgs runs Claude Code headless with read-only tools and no MCP
// servers, so the run cannot send messages or change anything by itself: only
// the bridge sends, and only to the chat that triggered the run. dontAsk denies
// whatever the allow list does not name, whatever the user's default mode is.
var DefaultClaudeArgs = []string{
	"-p",
	"--output-format", "text",
	"--tools", "Read,Grep,Glob,WebSearch",
	"--allowedTools", "Read,Grep,Glob,WebSearch",
	"--permission-mode", "dontAsk",
	"--strict-mcp-config",
	"--no-session-persistence",
}

// DefaultClassifierArgs runs a small model with no tools at all: it only reads
// the conversation in its prompt and gives its verdict.
var DefaultClassifierArgs = []string{
	"-p",
	"--model", "haiku",
	"--output-format", "text",
	"--tools", "",
	"--permission-mode", "dontAsk",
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
	setDefault(&cfg.FollowupSeconds, 600)
	setDefault(&cfg.TaskTimeoutSeconds, 900)
	setDefault(&cfg.MaxAttachmentMB, 50)
	setDefault(&cfg.TranscribeTimeoutSec, 300)
	setDefault(&cfg.WorkingAfterSeconds, 30)
	setText := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	setText(&cfg.WaitingReaction, "⏳")
	setText(&cfg.AckReaction, "👀")
	setText(&cfg.DoneReaction, "✅")
	setText(&cfg.FailedReaction, "❌")
	if cfg.ClaudePath == "" {
		cfg.ClaudePath = "claude"
	}
	if len(cfg.ClaudeArgs) == 0 {
		cfg.ClaudeArgs = DefaultClaudeArgs
	}
	if len(cfg.ClassifierArgs) == 0 {
		cfg.ClassifierArgs = DefaultClassifierArgs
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
		if r.TaskPromptFile != "" && len(r.TaskArgs) == 0 {
			return nil, fmt.Errorf("rule %d: task_prompt_file needs task_args, which say what the task run may do", i)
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

// StripReplyPrefix removes any reply prefix the run wrote itself: it sees its
// earlier replies in the conversation and may copy the prefix, which the bridge
// adds anyway. The bare form without leading symbols ("Claude:" for
// "🤖 Claude:") counts too.
func (cfg *TriggerConfig) StripReplyPrefix(reply string) string {
	full := strings.TrimSpace(cfg.ReplyPrefix)
	bare := strings.TrimLeftFunc(full, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	text := strings.TrimSpace(reply)
	for {
		trimmed := text
		for _, p := range []string{full, bare} {
			if p != "" && strings.HasPrefix(trimmed, p) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, p))
				break
			}
		}
		if trimmed == text {
			return text
		}
		text = trimmed
	}
}

// FormatReply puts the reply prefix in front of a reply, once.
func (cfg *TriggerConfig) FormatReply(reply string) string {
	return strings.TrimSpace(cfg.ReplyPrefix) + " " + cfg.StripReplyPrefix(reply)
}

// IsReply reports whether a message is a reply the trigger sent.
func (cfg *TriggerConfig) IsReply(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), strings.TrimSpace(cfg.ReplyPrefix))
}

// Watches reports whether a message may start or feed a run: it is not one of
// our own replies and it is recent (WhatsApp delivers the messages missed while
// offline as new events after a reconnect).
func (cfg *TriggerConfig) Watches(content string, sent, now time.Time) bool {
	return !cfg.IsReply(content) && now.Sub(sent) <= time.Duration(cfg.MaxAgeSeconds)*time.Second
}

// Mentions reports whether a message should start a run at once: it is watched
// and names a keyword.
func (cfg *TriggerConfig) Mentions(rule *TriggerRule, content string, sent, now time.Time) bool {
	return cfg.Watches(content, sent, now) && rule.keywordRe.MatchString(content)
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

// ParseVerdict reports whether the classifier said the batch needs an answer.
// It reads the last non-empty line, ignoring markdown around it ("**YES**",
// "`VERDICT: YES`") and the VERDICT: label; anything but a clear YES is a no.
func ParseVerdict(output string) bool {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := strings.ToUpper(strings.Trim(lines[len(lines)-1], "`*_\"' \t\r"))
	last = strings.TrimSpace(strings.TrimPrefix(last, ClassifierVerdictLabel))
	last = strings.TrimLeft(last, "`*_\"' ")
	return strings.HasPrefix(last, ClassifierYes)
}

const (
	attachDirective = "ATTACH:"
	taskDirective   = "TASK:"
)

// RunOutput is a run's answer split into the text to send and its directives.
type RunOutput struct {
	Text        string
	Attachments []string
	Task        string
}

// ParseRunOutput takes the directive lines out of a reply. Directives are
// whole lines starting with ATTACH: or TASK: (any case); the rest is the text.
func ParseRunOutput(reply string) RunOutput {
	var out RunOutput
	var text []string
	for _, line := range strings.Split(reply, "\n") {
		trimmed := strings.Trim(strings.TrimSpace(line), "`*")
		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, attachDirective):
			if p := strings.Trim(trimmed[len(attachDirective):], " \t*`\"'"); p != "" {
				out.Attachments = append(out.Attachments, p)
			}
		case strings.HasPrefix(upper, taskDirective):
			if task := strings.Trim(trimmed[len(taskDirective):], " \t*`"); task != "" {
				out.Task = task
			}
		default:
			text = append(text, line)
		}
	}
	out.Text = strings.TrimSpace(strings.Join(text, "\n"))
	return out
}

// ResolveAttachment returns the absolute path of a file the run asked to send,
// or an error when it is not a regular file inside workdir (outside .git and
// .claude) or is larger than maxBytes.
func ResolveAttachment(workdir, path string, maxBytes int64) (string, error) {
	root, err := filepath.Abs(workdir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return "", fmt.Errorf("workdir: %w", err)
	}
	p := filepath.FromSlash(path)
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside %s", path, workdir)
	}
	first := strings.ToLower(strings.SplitN(rel, string(filepath.Separator), 2)[0])
	if first == ".git" || first == ".claude" {
		return "", fmt.Errorf("%s is in %s, which is never sent", path, first)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return "", fmt.Errorf("%s is %d bytes, over the %d limit", path, info.Size(), maxBytes)
	}
	return real, nil
}

// repliedWithin reports whether the last reply of ours before since is at most
// window older than since.
func repliedWithin(cfg *TriggerConfig, messages []Message, since time.Time, window time.Duration) bool {
	var last time.Time
	for _, m := range messages {
		if m.IsFromMe && cfg.IsReply(m.Content) && m.Time.Before(since) && m.Time.After(last) {
			last = m.Time
		}
	}
	return !last.IsZero() && since.Sub(last) <= window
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
	if m.IsFromMe && cfg.IsReply(text) {
		// Show earlier replies without the prefix, so the run does not copy it.
		text = cfg.StripReplyPrefix(text)
	}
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

// writeTranscript writes the conversation, marking the messages at or after since.
func writeTranscript(b *strings.Builder, cfg *TriggerConfig, rule *TriggerRule, messages []Message, since time.Time) {
	for _, m := range messages {
		marker := "   "
		if !m.Time.Before(since) {
			marker = ">> "
		}
		b.WriteString(marker)
		b.WriteString(TranscriptLine(cfg, rule, m))
		b.WriteString("\n")
	}
}

// BuildPrompt joins the instructions with the recent conversation. messages are
// in chronological order; the ones at or after since are the new ones. byName
// says whether a trigger word started the run, rather than the filter or a
// follow-up: the instructions may give a run called by name a wider scope.
func BuildPrompt(cfg *TriggerConfig, rule *TriggerRule, instructions string, messages []Message, since time.Time, byName bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(instructions))
	b.WriteString("\n\n---\n\n")
	fmt.Fprintf(&b, "WhatsApp chat between %s and %s. Your trigger words: %s.\n",
		cfg.OwnerName, rule.ContactName, strings.Join(rule.Keywords, ", "))
	if byName {
		b.WriteString(calledByNameNote)
	} else {
		b.WriteString(notCalledByNameNote)
	}
	b.WriteString(mediaNote)
	fmt.Fprintf(&b, "Messages marked with >> arrived since the one that triggered you (%s).\n\n",
		since.Local().Format("02/01 15:04:05"))
	writeTranscript(&b, cfg, rule, messages, since)
	fmt.Fprintf(&b, "\nReply with the WhatsApp message to send to %s, or exactly %s.\n", rule.ContactName, NoReplyMarker)
	return b.String()
}

// How the run was started, for instructions that scope a run by it.
const (
	calledByNameNote    = "How you were started: CALLED BY NAME (a trigger word is in the new messages, or they answer one of your messages with WhatsApp's Reply).\n"
	notCalledByNameNote = "How you were started: NOT CALLED BY NAME (the work filter, or a follow-up to one of your replies, started you).\n"
)

// mediaNote tells the run how media appear in the transcript.
const mediaNote = "Photos and documents appear as [image <path>] or [document <path>]: open the path with the Read tool to see them. " +
	"Voice notes appear as [audio] followed by their transcript (automatic, it may contain mistakes).\n"

// BuildTaskPrompt asks the task run to do what an earlier run asked for.
func BuildTaskPrompt(cfg *TriggerConfig, rule *TriggerRule, instructions string, messages []Message, task string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(instructions))
	b.WriteString("\n\n---\n\n")
	fmt.Fprintf(&b, "WhatsApp chat between %s and %s, most recent last.\n", cfg.OwnerName, rule.ContactName)
	b.WriteString(mediaNote + "\n")
	writeTranscript(&b, cfg, rule, messages, time.Now().Add(time.Hour))
	fmt.Fprintf(&b, "\nThe task, as the conversation agreed it: %s\n", task)
	fmt.Fprintf(&b, "\nWhen done, reply with the WhatsApp message to send to %s, followed by one %s line per file to send.\n",
		rule.ContactName, attachDirective)
	return b.String()
}

// BuildClassifierPrompt asks the classifier whether the new messages need an answer.
func BuildClassifierPrompt(cfg *TriggerConfig, rule *TriggerRule, instructions string, messages []Message, since time.Time) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(instructions))
	b.WriteString("\n\n---\n\n")
	fmt.Fprintf(&b, "WhatsApp chat between %s and %s. Lines from \"Claude (you)\" are the assistant's earlier replies.\n",
		cfg.OwnerName, rule.ContactName)
	b.WriteString("Messages marked with >> are the new ones.\n\n")
	writeTranscript(&b, cfg, rule, messages, since)
	fmt.Fprintf(&b, "\nEnd with a last line that reads exactly %s %s or %s NO.\n", ClassifierVerdictLabel, ClassifierYes, ClassifierVerdictLabel)
	return b.String()
}

// runCLI runs Claude Code in the rule's working folder with the prompt on stdin.
func runCLI(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, args []string, prompt string) (string, error) {
	if dir := MediaDir(rule.ChatJID); dir != "" {
		// Last, so it also ends a variadic flag such as --allowedTools.
		args = append(append([]string(nil), args...), "--add-dir", dir)
	}
	cmd := exec.CommandContext(ctx, cfg.ClaudePath, args...)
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

// MediaDir is the absolute folder where the bridge downloads a chat's media,
// or "" when it does not exist yet.
func MediaDir(chatJID string) string {
	dir, err := filepath.Abs(filepath.Join("store", strings.ReplaceAll(chatJID, ":", "_")))
	if err != nil {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// Transcribe sends an audio file to an OpenAI-compatible transcription
// endpoint and returns the text.
func Transcribe(ctx context.Context, cfg *TriggerConfig, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	if cfg.TranscribeModel != "" {
		w.WriteField("model", cfg.TranscribeModel)
	}
	if cfg.TranscribeLanguage != "" {
		w.WriteField("language", cfg.TranscribeLanguage)
	}
	w.WriteField("response_format", "json")
	if err := w.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TranscribeURL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("transcription returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("transcription answer is not JSON: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}

// RunClaude runs the full answer.
func RunClaude(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
	return runCLI(ctx, cfg, rule, cfg.ClaudeArgs, prompt)
}

// RunTask runs a task with the rule's task arguments.
func RunTask(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
	return runCLI(ctx, cfg, rule, rule.TaskArgs, prompt)
}

// RunClassifier runs the small model that decides whether a batch needs an answer.
func RunClassifier(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
	return runCLI(ctx, cfg, rule, cfg.ClassifierArgs, prompt)
}

type runnerFunc func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error)

// pendingBatch is a batch of messages without keywords waiting for silence.
type pendingBatch struct {
	timer *time.Timer
	first time.Time // when the first message of the batch arrived here
	since time.Time // timestamp of the first message of the batch
}

// messageRef is the message a run reacts to: the one that started it.
type messageRef struct {
	id     string
	fromMe bool
}

// waitingRef is a message that has to wait for another run to end. shown is
// closed once its waiting reaction was sent, so that the next one follows it.
type waitingRef struct {
	messageRef
	shown chan struct{}
}

// Trigger watches incoming messages and runs Claude when a rule matches.
type Trigger struct {
	path       string
	store      *MessageStore
	send       func(chatJID, text string) error
	sendFile   func(chatJID, path string) error
	fetchMedia func(chatJID, messageID string) (string, error)
	react      func(chatJID, messageID string, fromMe bool, emoji string) error
	transcribe func(ctx context.Context, cfg *TriggerConfig, path string) (string, error)
	taskRunner runnerFunc
	runner     runnerFunc
	classifier runnerFunc
	logf       func(format string, args ...interface{})
	now        func() time.Time
	sleep      func(time.Duration)

	mu            sync.Mutex
	cfg           *TriggerConfig
	modTime       time.Time
	seen          map[string]time.Time
	pending       map[string]*pendingBatch
	keywordQueued map[string]bool
	running       map[string]*sync.Mutex
	// target is, per chat, the latest message that started or joined a run
	// not yet started: the next run reacts to it.
	target map[string]messageRef
	// active counts, per chat, the runs going or queued behind the chat's lock.
	active map[string]int
	// waiting holds, per chat, the messages showing the waiting reaction. The
	// next run takes them all, as it reads the whole recent conversation.
	waiting map[string][]waitingRef
}

// NewTrigger creates a trigger reading its configuration from path.
func NewTrigger(path string, store *MessageStore, send func(chatJID, text string) error, logf func(string, ...interface{})) *Trigger {
	return &Trigger{
		path:          path,
		store:         store,
		send:          send,
		runner:        RunClaude,
		classifier:    RunClassifier,
		taskRunner:    RunTask,
		transcribe:    Transcribe,
		logf:          logf,
		now:           time.Now,
		sleep:         time.Sleep,
		seen:          map[string]time.Time{},
		pending:       map[string]*pendingBatch{},
		keywordQueued: map[string]bool{},
		running:       map[string]*sync.Mutex{},
		target:        map[string]messageRef{},
		active:        map[string]int{},
		waiting:       map[string][]waitingRef{},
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

// OnMessage is called for every message the bridge stored. content is the
// message's own text, without any quoted message.
func (t *Trigger) OnMessage(chatJID, messageID, content, mediaType, quotedID string, sent time.Time, fromMe bool) {
	t.mu.Lock()
	cfg := t.config()
	if cfg == nil || cfg.Role == RoleOff {
		t.mu.Unlock()
		return
	}
	rule := cfg.RuleFor(chatJID)
	if rule == nil {
		t.mu.Unlock()
		return
	}
	now := t.now()
	key := chatJID + "/" + messageID
	_, done := t.seen[key]
	// A voice note is transcribed first; its transcript then goes through the
	// keywords and the classifier like any text.
	if mediaType == "audio" && strings.TrimSpace(content) == "" && !done && cfg.TranscribeURL != "" &&
		t.fetchMedia != nil && cfg.Watches(content, sent, now) {
		t.seen[key] = now
		t.mu.Unlock()
		go t.transcribeAndHandle(cfg, chatJID, messageID, quotedID, sent, fromMe)
		return
	}
	t.mu.Unlock()
	t.handleText(chatJID, messageID, content, quotedID, sent, fromMe, false)
}

// transcribeAndHandle downloads and transcribes a voice note, stores the
// transcript as the message's text and handles it like a text message.
func (t *Trigger) transcribeAndHandle(cfg *TriggerConfig, chatJID, messageID, quotedID string, sent time.Time, fromMe bool) {
	path, err := t.fetchMedia(chatJID, messageID)
	if err != nil {
		t.logf("Trigger: cannot download voice note %s in %s: %v", messageID, chatJID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TranscribeTimeoutSec)*time.Second)
	defer cancel()
	start := time.Now()
	text, err := t.transcribe(ctx, cfg, path)
	if err != nil {
		t.logf("Trigger: cannot transcribe voice note %s in %s: %v", messageID, chatJID, err)
		return
	}
	if text == "" {
		t.logf("Trigger: voice note %s in %s has no speech", messageID, chatJID)
		return
	}
	if err := t.store.SetContent(messageID, chatJID, text); err != nil {
		t.logf("Trigger: cannot store the transcript of %s: %v", messageID, err)
	}
	t.logf("Trigger: transcribed voice note %s in %s in %s (%d characters)", messageID, chatJID, time.Since(start).Round(time.Second), len(text))
	// The transcription may take longer than max_age_seconds: the age was
	// checked when the voice note arrived.
	t.handleText(chatJID, messageID, text, quotedID, sent, fromMe, true)
}

// handleText decides what a text message (or a transcript) starts. quotedID is
// the message it answers with WhatsApp's Reply, if any. With transcribed, the
// message was already checked for age and marked as seen.
func (t *Trigger) handleText(chatJID, messageID, content, quotedID string, sent time.Time, fromMe, transcribed bool) {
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
	key := chatJID + "/" + messageID
	// ageNow is the time the message's age is measured at: for a transcript,
	// its arrival, as the age was checked then.
	ageNow := now
	if transcribed {
		ageNow = sent
		if cfg.IsReply(content) {
			return
		}
	} else if _, done := t.seen[key]; done || !cfg.Watches(content, sent, now) {
		return
	}
	t.seen[key] = now
	for k, at := range t.seen {
		if now.Sub(at) > time.Hour {
			delete(t.seen, k)
		}
	}

	// A keyword, or a Reply to one of our messages, answers at once. The run
	// reads the whole recent conversation, so it also covers a batch waiting
	// for silence.
	if cfg.Mentions(rule, content, sent, ageNow) || t.quotesOurReply(cfg, chatJID, quotedID) {
		if p, ok := t.pending[chatJID]; ok {
			p.timer.Stop()
			delete(t.pending, chatJID)
		}
		t.target[chatJID] = messageRef{messageID, fromMe}
		if t.keywordQueued[chatJID] {
			// One of the active runs is the queued one this message joins.
			if t.active[chatJID] > 1 {
				t.markWaiting(cfg, chatJID, messageRef{messageID, fromMe})
			}
			return
		}
		if t.active[chatJID] > 0 {
			t.markWaiting(cfg, chatJID, messageRef{messageID, fromMe})
		}
		t.keywordQueued[chatJID] = true
		t.active[chatJID]++
		t.logf("Trigger: message %s in %s calls us (keyword or Reply), answering now", messageID, chatJID)
		go t.execute(chatJID, sent, false)
		return
	}

	// Without a filter, a batch opens only for a follow-up: the contact
	// writing within followup_seconds of one of our replies.
	if rule.ClassifierPromptFile == "" {
		if _, ok := t.pending[chatJID]; !ok && (fromMe || !t.inFollowup(cfg, chatJID, sent)) {
			return
		}
	}
	// A follow-up that comes while a run is going waits for it. A message only
	// the filter may pick up shows nothing: it is probably not for us.
	if !fromMe && t.active[chatJID] > 0 && t.inFollowup(cfg, chatJID, sent) {
		t.markWaiting(cfg, chatJID, messageRef{messageID, fromMe})
	}
	// Any message in the chat, from either side, pushes a waiting batch back,
	// up to max_debounce_seconds after its first message.
	if p, ok := t.pending[chatJID]; ok {
		if now.Sub(p.first) < time.Duration(cfg.MaxDebounceSeconds)*time.Second {
			p.timer.Reset(time.Duration(cfg.DebounceSeconds) * time.Second)
		}
		t.target[chatJID] = messageRef{messageID, fromMe}
		return
	}
	// Only the contact opens a batch: the owner does not ask himself questions.
	if fromMe {
		return
	}
	t.target[chatJID] = messageRef{messageID, fromMe}
	p := &pendingBatch{first: now, since: sent}
	p.timer = time.AfterFunc(time.Duration(cfg.DebounceSeconds)*time.Second, func() {
		t.mu.Lock()
		if t.pending[chatJID] != p {
			t.mu.Unlock()
			return
		}
		delete(t.pending, chatJID)
		t.active[chatJID]++
		t.mu.Unlock()
		t.execute(chatJID, p.since, true)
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

// markWaiting shows on a message that it has to wait for the run in progress.
// A fallback shows nothing: the primary handles the message, and both react
// from the same account. t.mu must be held.
func (t *Trigger) markWaiting(cfg *TriggerConfig, chatJID string, ref messageRef) {
	if cfg.Role != RolePrimary {
		return
	}
	w := waitingRef{ref, make(chan struct{})}
	t.waiting[chatJID] = append(t.waiting[chatJID], w)
	t.logf("Trigger: message %s in %s waits for the run in progress", ref.id, chatJID)
	go func() {
		defer close(w.shown)
		t.reactTo(chatJID, ref, cfg.WaitingReaction)
	}()
}

// execute answers in a chat. With classify, the classifier first decides
// whether the messages since since need an answer at all. The caller has
// already counted the run in t.active.
func (t *Trigger) execute(chatJID string, since time.Time, classify bool) {
	lock := t.chatLock(chatJID)
	lock.Lock()
	defer lock.Unlock()
	defer func() {
		t.mu.Lock()
		t.active[chatJID]--
		t.mu.Unlock()
	}()

	t.mu.Lock()
	if !classify {
		// From here on a new keyword needs a run of its own.
		t.keywordQueued[chatJID] = false
	}
	waiting := t.waiting[chatJID]
	delete(t.waiting, chatJID)
	cfg := t.config()
	t.mu.Unlock()
	refs := make([]messageRef, 0, len(waiting)+1)
	for _, w := range waiting {
		<-w.shown
		refs = append(refs, w.messageRef)
	}
	reactAll := func(emoji string) {
		for _, ref := range refs {
			t.reactTo(chatJID, ref, emoji)
		}
	}
	// Until the run takes the messages on, leaving takes the waiting reaction
	// back.
	takenOn := false
	defer func() {
		if !takenOn {
			reactAll("")
		}
	}()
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

	byName := !classify
	t.mu.Lock()
	ref := t.target[chatJID]
	delete(t.target, chatJID)
	t.mu.Unlock()
	if classify && t.inFollowup(cfg, chatJID, since) {
		t.logf("Trigger: %s is answering a reply of ours, skipping the classifier", chatJID)
		classify = false
	}
	if classify && rule.ClassifierPromptFile == "" {
		t.logf("Trigger: no keyword, no follow-up and no filter in %s, nothing to do", chatJID)
		return
	}
	if classify {
		needed, err := t.classify(cfg, rule, since)
		if err != nil {
			t.logf("Trigger: classifier run for %s failed: %v", chatJID, err)
			return
		}
		if !needed {
			t.logf("Trigger: the classifier found nothing to answer in %s", chatJID)
			return
		}
		t.logf("Trigger: the classifier found an open question in %s, answering", chatJID)
	}

	takenOn = true
	if ref.id != "" && !slices.Contains(refs, ref) {
		refs = append(refs, ref)
	}
	reactAll(cfg.AckReaction)
	stopNotice := t.workingNotice(cfg, chatJID)
	reply, err := t.ask(cfg, rule, since, byName)
	stopNotice()
	if err != nil {
		t.logf("Trigger: Claude run for %s failed: %v", chatJID, err)
		reactAll(cfg.FailedReaction)
		return
	}
	if reply == "" {
		t.logf("Trigger: Claude decided the message in %s was not for it", chatJID)
		reactAll("")
		return
	}
	if cfg.Role == RoleFallback && t.answeredSince(cfg, chatJID, since) {
		t.logf("Trigger: the primary answered in %s while this run was going, dropping its reply", chatJID)
		return
	}
	out := ParseRunOutput(reply)
	if !t.deliver(cfg, rule, out) {
		reactAll(cfg.FailedReaction)
		return
	}
	if out.Task == "" {
		reactAll(cfg.DoneReaction)
		return
	}
	if rule.TaskPromptFile == "" {
		t.logf("Trigger: the run asked for a task in %s but the rule has no task_prompt_file: %s", chatJID, out.Task)
		reactAll(cfg.DoneReaction)
		return
	}
	t.logf("Trigger: starting a task in %s: %s", chatJID, out.Task)
	if out.Text == "" && cfg.WorkingText != "" {
		t.send(chatJID, cfg.FormatReply(cfg.WorkingText))
	}
	result, err := t.runTask(cfg, rule, out.Task)
	if err != nil {
		t.logf("Trigger: task run for %s failed: %v", chatJID, err)
		if cfg.TaskFailedText != "" {
			t.send(chatJID, cfg.FormatReply(cfg.TaskFailedText))
		}
		reactAll(cfg.FailedReaction)
		return
	}
	taskOut := ParseRunOutput(result)
	if taskOut.Task != "" {
		t.logf("Trigger: a task run cannot start another task, ignoring: %s", taskOut.Task)
	}
	if t.deliver(cfg, rule, taskOut) {
		reactAll(cfg.DoneReaction)
	} else {
		reactAll(cfg.FailedReaction)
	}
}

// quotesOurReply reports whether quotedID is one of our replies in chatJID.
func (t *Trigger) quotesOurReply(cfg *TriggerConfig, chatJID, quotedID string) bool {
	if quotedID == "" || t.store == nil {
		return false
	}
	var content string
	var fromMe bool
	err := t.store.db.QueryRow("SELECT content, is_from_me FROM messages WHERE id = ? AND chat_jid = ?", quotedID, chatJID).Scan(&content, &fromMe)
	return err == nil && fromMe && cfg.IsReply(content)
}

// reactTo sets the reaction on the message that started a run; an empty emoji
// removes it. A reaction replaces the account's earlier one on that message.
func (t *Trigger) reactTo(chatJID string, ref messageRef, emoji string) {
	if t.react == nil || ref.id == "" {
		return
	}
	if err := t.react(chatJID, ref.id, ref.fromMe, emoji); err != nil {
		t.logf("Trigger: reacting %q to %s in %s failed: %v", emoji, ref.id, chatJID, err)
	}
}

// workingNotice sends working_text if the run is still going after
// working_after_seconds. The returned function cancels it.
func (t *Trigger) workingNotice(cfg *TriggerConfig, chatJID string) func() {
	if cfg.WorkingText == "" {
		return func() {}
	}
	timer := time.AfterFunc(time.Duration(cfg.WorkingAfterSeconds)*time.Second, func() {
		t.logf("Trigger: the run in %s is taking a while, telling the chat", chatJID)
		if err := t.send(chatJID, cfg.FormatReply(cfg.WorkingText)); err != nil {
			t.logf("Trigger: sending the working notice to %s failed: %v", chatJID, err)
		}
	})
	return func() { timer.Stop() }
}

// deliver sends a run's text and attachments to the rule's chat. It reports
// false when the text could not be sent.
func (t *Trigger) deliver(cfg *TriggerConfig, rule *TriggerRule, out RunOutput) bool {
	chatJID := rule.ChatJID
	if out.Text != "" {
		if err := t.send(chatJID, cfg.FormatReply(out.Text)); err != nil {
			t.logf("Trigger: sending the reply to %s failed: %v", chatJID, err)
			return false
		}
		t.logf("Trigger: replied in %s (%d characters)", chatJID, len(out.Text))
	}
	for _, a := range out.Attachments {
		path, err := ResolveAttachment(rule.Workdir, a, int64(cfg.MaxAttachmentMB)<<20)
		if err != nil {
			t.logf("Trigger: not sending %q to %s: %v", a, chatJID, err)
			continue
		}
		if t.sendFile == nil {
			t.logf("Trigger: no file sender, not sending %s", path)
			continue
		}
		if err := t.sendFile(chatJID, path); err != nil {
			t.logf("Trigger: sending %s to %s failed: %v", path, chatJID, err)
			continue
		}
		t.logf("Trigger: sent %s to %s", path, chatJID)
	}
	return true
}

// inFollowup reports whether a reply of ours came at most followup_seconds
// before since.
func (t *Trigger) inFollowup(cfg *TriggerConfig, chatJID string, since time.Time) bool {
	recent, err := t.recentMessages(chatJID, cfg.ContextMessages)
	if err != nil {
		return false
	}
	return repliedWithin(cfg, recent, since, time.Duration(cfg.FollowupSeconds)*time.Second)
}

// runTask runs the rule's task prompt for task on the stored conversation.
func (t *Trigger) runTask(cfg *TriggerConfig, rule *TriggerRule, task string) (string, error) {
	instructions, err := os.ReadFile(rule.TaskPromptFile)
	if err != nil {
		return "", fmt.Errorf("reading task prompt file: %w", err)
	}
	recent, err := t.recentMessages(rule.ChatJID, cfg.ContextMessages)
	if err != nil {
		return "", err
	}
	prompt := BuildTaskPrompt(cfg, rule, string(instructions), t.withMediaPaths(rule.ChatJID, recent), task)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TaskTimeoutSeconds)*time.Second)
	defer cancel()
	out, err := t.taskRunner(ctx, cfg, rule, prompt)
	if err != nil {
		return "", err
	}
	return ParseReply(cfg.StripReplyPrefix(out)), nil
}

// readableMedia are the media types the run can open with Read.
var readableMedia = map[string]bool{"image": true, "document": true}

// withMediaPaths returns a copy of messages where each photo or document shows
// its local path in place of its file name, downloading it when needed. A file
// that cannot be downloaded (WhatsApp keeps media for a limited time) is marked
// as not available.
func (t *Trigger) withMediaPaths(chatJID string, messages []Message) []Message {
	out := append([]Message(nil), messages...)
	if t.fetchMedia == nil {
		return out
	}
	for i := range out {
		m := &out[i]
		if !readableMedia[m.MediaType] || m.ID == "" {
			continue
		}
		path, err := t.fetchMedia(chatJID, m.ID)
		if err != nil {
			t.logf("Trigger: cannot download %s %s in %s: %v", m.MediaType, m.ID, chatJID, err)
			m.Filename = strings.TrimSpace(m.Filename + " (not available)")
			continue
		}
		m.Filename = path
	}
	return out
}

// recentMessages returns the last n messages of the chat, oldest first.
func (t *Trigger) recentMessages(chatJID string, n int) ([]Message, error) {
	recent, err := t.store.GetMessages(chatJID, n)
	if err != nil {
		return nil, fmt.Errorf("reading the conversation: %w", err)
	}
	// GetMessages returns the newest first.
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return recent, nil
}

// classify asks the classifier whether the messages since since need an answer.
func (t *Trigger) classify(cfg *TriggerConfig, rule *TriggerRule, since time.Time) (bool, error) {
	recent, err := t.recentMessages(rule.ChatJID, cfg.ContextMessages)
	if err != nil {
		return false, err
	}
	needed, _, err := t.classifyMessages(cfg, rule, recent, since)
	return needed, err
}

// classifyMessages returns the verdict and the classifier's raw output.
func (t *Trigger) classifyMessages(cfg *TriggerConfig, rule *TriggerRule, messages []Message, since time.Time) (bool, string, error) {
	instructions, err := os.ReadFile(rule.ClassifierPromptFile)
	if err != nil {
		return false, "", fmt.Errorf("reading classifier prompt file: %w", err)
	}
	prompt := BuildClassifierPrompt(cfg, rule, string(instructions), messages, since)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	out, err := t.classifier(ctx, cfg, rule, prompt)
	if err != nil {
		return false, "", err
	}
	return ParseVerdict(out), strings.TrimSpace(out), nil
}

// ask builds the prompt from the stored conversation and runs Claude.
func (t *Trigger) ask(cfg *TriggerConfig, rule *TriggerRule, since time.Time, byName bool) (string, error) {
	recent, err := t.recentMessages(rule.ChatJID, cfg.ContextMessages)
	if err != nil {
		return "", err
	}
	return t.askMessages(cfg, rule, recent, since, byName)
}

func (t *Trigger) askMessages(cfg *TriggerConfig, rule *TriggerRule, messages []Message, since time.Time, byName bool) (string, error) {
	instructions, err := os.ReadFile(rule.PromptFile)
	if err != nil {
		return "", fmt.Errorf("reading prompt file: %w", err)
	}
	prompt := BuildPrompt(cfg, rule, string(instructions), t.withMediaPaths(rule.ChatJID, messages), since, byName)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	out, err := t.runner(ctx, cfg, rule, prompt)
	if err != nil {
		return "", err
	}
	// Strip a copied prefix first, so "🤖 Claude: NO_REPLY" still means no reply.
	return ParseReply(cfg.StripReplyPrefix(out)), nil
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

// RunTaskNow runs the rule's task run for chatJID on the stored conversation,
// as a TASK line would, and prints its message and files instead of sending
// them. Unlike a dry run it does the task: files, commits and email drafts.
func (t *Trigger) RunTaskNow(chatJID, task string) error {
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
	if rule.TaskPromptFile == "" {
		return fmt.Errorf("the rule for %s has no task_prompt_file", rule.ChatJID)
	}
	start := time.Now()
	reply, err := t.runTask(cfg, rule, task)
	if err != nil {
		return err
	}
	fmt.Printf("Task run answered in %s\n", time.Since(start).Round(time.Second))
	out := ParseRunOutput(reply)
	fmt.Printf("Would send:\n%s\n", cfg.FormatReply(out.Text))
	maxBytes := int64(cfg.MaxAttachmentMB) << 20
	for _, a := range out.Attachments {
		if path, err := ResolveAttachment(rule.Workdir, a, maxBytes); err != nil {
			fmt.Printf("Would NOT attach %s: %v\n", a, err)
		} else {
			fmt.Printf("Would attach %s\n", path)
		}
	}
	return nil
}

// DryRun runs the configured rule for chatJID as if extra had just arrived from
// the contact, and prints the reply instead of sending it. A message without a
// keyword goes through the classifier first, as it would live.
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
	mentions := cfg.Mentions(rule, extra, now, now)
	fmt.Printf("Mentions a keyword: %v\n", mentions)

	recent, err := t.recentMessages(rule.ChatJID, cfg.ContextMessages-1)
	if err != nil {
		return err
	}
	recent = append(recent, Message{Time: now, Content: extra})

	followup := repliedWithin(cfg, recent, now, time.Duration(cfg.FollowupSeconds)*time.Second)
	if !mentions && !followup && rule.ClassifierPromptFile == "" {
		fmt.Println("No keyword, no follow-up and no classifier_prompt_file: would not reply.")
		return nil
	}
	if !mentions && followup {
		fmt.Println("Answers a reply of ours: skipping the classifier.")
	}
	if !mentions && !followup {
		if rule.ClassifierPromptFile == "" {
			fmt.Println("No keyword and no classifier_prompt_file: would not reply.")
			return nil
		}
		start := time.Now()
		needed, raw, err := t.classifyMessages(cfg, rule, recent, now)
		if err != nil {
			return err
		}
		fmt.Printf("Classifier answered in %s: %q, needs an answer = %v\n", time.Since(start).Round(time.Second), raw, needed)
		if !needed {
			fmt.Println("Would not reply (classifier said NO).")
			return nil
		}
	}

	start := time.Now()
	reply, err := t.askMessages(cfg, rule, recent, now, mentions)
	if err != nil {
		return err
	}
	fmt.Printf("Claude answered in %s\n", time.Since(start).Round(time.Second))
	if reply == "" {
		fmt.Println("Would not reply (" + NoReplyMarker + ").")
		return nil
	}
	out := ParseRunOutput(reply)
	if out.Text != "" {
		fmt.Println("Would send:\n" + cfg.FormatReply(out.Text))
	}
	for _, a := range out.Attachments {
		if path, err := ResolveAttachment(rule.Workdir, a, int64(cfg.MaxAttachmentMB)<<20); err != nil {
			fmt.Printf("Would NOT attach %q: %v\n", a, err)
		} else {
			fmt.Printf("Would attach: %s\n", path)
		}
	}
	if out.Task != "" {
		fmt.Printf("Would start a task (not run in a dry run, it may write): %s\n", out.Task)
	}
	return nil
}
