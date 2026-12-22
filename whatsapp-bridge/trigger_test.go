package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

const testChat = "105931224416508@lid"

func testConfig(t *testing.T, role string) *TriggerConfig {
	t.Helper()
	cfg, err := ParseTriggerConfig([]byte(`{
		"role": "` + role + `",
		"owner_name": "Michael",
		"reply_prefix": "🤖 Claude:",
		"rules": [{
			"chat_jid": "` + testChat + `",
			"contact_name": "Lisa",
			"keywords": ["Claude", "Coso", "Claudio", "Claudiano"],
			"workdir": ".",
			"prompt_file": "prompt.md"
		}]
	}`))
	if err != nil {
		t.Fatalf("ParseTriggerConfig: %v", err)
	}
	return cfg
}

func TestParseTriggerConfigDefaultsAndValidation(t *testing.T) {
	cfg := testConfig(t, "")
	if cfg.Role != RolePrimary || cfg.DebounceSeconds != 10 || cfg.MaxAgeSeconds != 120 || cfg.ClaudePath != "claude" {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	if len(cfg.ClaudeArgs) == 0 || cfg.ClaudeArgs[0] != "-p" {
		t.Errorf("default Claude args missing: %v", cfg.ClaudeArgs)
	}

	bad := map[string]string{
		"unknown role":    `{"role":"leader","reply_prefix":"x"}`,
		"no prefix":       `{"role":"primary"}`,
		"rule no keyword": `{"reply_prefix":"x","rules":[{"chat_jid":"a","workdir":".","prompt_file":"p"}]}`,
		"rule no workdir": `{"reply_prefix":"x","rules":[{"chat_jid":"a","keywords":["k"],"prompt_file":"p"}]}`,
		"not JSON":        `{`,
	}
	for name, data := range bad {
		if _, err := ParseTriggerConfig([]byte(data)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestMentionsMatchesWholeKeywordsOnly(t *testing.T) {
	cfg := testConfig(t, RolePrimary)
	rule := cfg.RuleFor(testChat)
	now := time.Now()
	tests := []struct {
		text string
		want bool
	}{
		{"Chiedi a Claudio quanto tempo ho", true},
		{"claude, mi aiuti?", true},
		{"CLAUDIANO dove sei", true},
		{"passami il coso", true},
		{"Coso!", true},
		{"(Claude)", true},
		{"Claudiocane non è una parola", false},
		{"Claudia arriva alle 5", false},
		{"cosone", false},
		{"nessuna parola", false},
		{"🤖 Claude: ecco la risposta", false},
		{"  🤖 Claude: con spazi davanti", false},
	}
	for _, tt := range tests {
		if got := cfg.Mentions(rule, tt.text, now, now); got != tt.want {
			t.Errorf("Mentions(%q) = %v, want %v", tt.text, got, tt.want)
		}
	}
}

func TestMentionsIgnoresOldMessages(t *testing.T) {
	cfg := testConfig(t, RolePrimary)
	rule := cfg.RuleFor(testChat)
	now := time.Now()
	if cfg.Mentions(rule, "Claude?", now.Add(-3*time.Minute), now) {
		t.Error("a message from 3 minutes ago, delivered after a reconnect, must not trigger")
	}
	if !cfg.Mentions(rule, "Claude?", now.Add(-time.Minute), now) {
		t.Error("a message from a minute ago must trigger")
	}
}

func TestParseReply(t *testing.T) {
	tests := map[string]string{
		"NO_REPLY":                 "",
		"  NO_REPLY\n":             "",
		"no_reply":                 "",
		"NO_REPLY - not for me":    "",
		"":                         "",
		"  Ciao Lisa, ecco...  \n": "Ciao Lisa, ecco...",
	}
	for in, want := range tests {
		if got := ParseReply(in); got != want {
			t.Errorf("ParseReply(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildPromptMarksNewMessagesAndSpeakers(t *testing.T) {
	cfg := testConfig(t, RolePrimary)
	rule := cfg.RuleFor(testChat)
	base := time.Date(2026, 12, 18, 14, 0, 0, 0, time.Local)
	messages := []Message{
		{Time: base, Content: "ciao", IsFromMe: true},
		{Time: base.Add(time.Minute), Content: "🤖 Claude: risposta vecchia", IsFromMe: true},
		{Time: base.Add(2 * time.Minute), Content: "Claudio quanti giorni ho?"},
		{Time: base.Add(3 * time.Minute), MediaType: "image", Content: ""},
	}
	prompt := BuildPrompt(cfg, rule, "INSTRUCTIONS", messages, base.Add(2*time.Minute), true)

	for _, want := range []string{
		"INSTRUCTIONS",
		"   [18/12 14:00] Michael: ciao",
		"   [18/12 14:01] Claude (you): risposta vecchia",
		">> [18/12 14:02] Lisa: Claudio quanti giorni ho?",
		">> [18/12 14:03] Lisa: [image]",
		"Claude, Coso, Claudio, Claudiano",
		calledByNameNote,
		NoReplyMarker,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if other := BuildPrompt(cfg, rule, "INSTRUCTIONS", messages, base, false); !strings.Contains(other, notCalledByNameNote) {
		t.Errorf("a run not called by name is not told so:\n%s", other)
	}
}

func TestReplyPrefixIsAddedOnce(t *testing.T) {
	// 18/12 17:01: Claude copied the prefix it saw in its earlier replies and
	// the reply went out as "🤖 Claude: 🤖 Claude: ...".
	cfg := testConfig(t, RolePrimary)
	tests := map[string]string{
		"Probabilmente sì.":                       "🤖 Claude: Probabilmente sì.",
		"🤖 Claude: Probabilmente sì.":             "🤖 Claude: Probabilmente sì.",
		"  🤖 Claude: 🤖 Claude: Probabilmente sì.": "🤖 Claude: Probabilmente sì.",
		"Claude: Probabilmente sì.":               "🤖 Claude: Probabilmente sì.",
		"Claude ha detto di sì.":                  "🤖 Claude: Claude ha detto di sì.",
	}
	for in, want := range tests {
		if got := cfg.FormatReply(in); got != want {
			t.Errorf("FormatReply(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestACopiedPrefixBeforeNoReplySendsNothing(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "🤖 Claude: NO_REPLY", "NO", false)
	f.message(t, "a", "c'è Claudio il collega", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 1 || len(sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; want a run and no reply", runs, sent)
	}
}

func TestKeywordAnswerCarriesThePrefixOnce(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "🤖 Claude: Hai 3 giorni.", "NO", false)
	f.message(t, "a", "Claudio quanto tempo ho?", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	if _, _, sent := f.counts(); len(sent) != 1 || sent[0] != testChat+"|🤖 Claude: Hai 3 giorni." {
		t.Fatalf("sent = %v", sent)
	}
}

func TestParseVerdict(t *testing.T) {
	tests := map[string]bool{
		"YES":                               true,
		"  yes\n":                           true,
		"YES, she asks":                     true,
		"**YES**":                           true,
		"`YES`":                             true,
		"`NO`":                              false,
		"1. sì\n2. sì\n3. sì\nVERDICT: YES": true,
		"1. sì\n2. no\n3. sì\nVERDICT: NO":  false,
		"YES on point 1\n**VERDICT: NO**":   false,
		"ragionamento\n`VERDICT: YES`\n\n":  true,
		"NO":                                false,
		"":                                  false,
		"maybe":                             false,
		"No, it's chat.":                    false,
	}
	for in, want := range tests {
		if got := ParseVerdict(in); got != want {
			t.Errorf("ParseVerdict(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestKeywordsInAQuotedMessageDoNotReachTheTrigger(t *testing.T) {
	// Replying to an old "🤖 Claude:" message quotes it; only the reply's own
	// text is the message content the trigger sees.
	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String("li preparerai te i moduli!"),
			ContextInfo: &waProto.ContextInfo{
				QuotedMessage: &waProto.Message{Conversation: proto.String("🤖 Claude: chiedi a Claudio")},
			},
		},
	}
	content := extractTextContent(msg)
	if content != "li preparerai te i moduli!" {
		t.Fatalf("content = %q, want only the reply's own text", content)
	}
	cfg := testConfig(t, RolePrimary)
	if now := time.Now(); cfg.Mentions(cfg.RuleFor(testChat), content, now, now) {
		t.Error("a keyword inside the quoted message must not trigger")
	}
}

// fakeTrigger is a trigger over a fresh message store with fake Claude runs
// and a fake send that stores the reply, as the bridge does.
type fakeTrigger struct {
	*Trigger
	store *MessageStore

	fmu         sync.Mutex
	sent        []string
	runs        int
	classifies  int
	reply       string
	verdict     string
	runGate     chan struct{} // when set, each run waits for a value from it
	runsStarted chan struct{}
	taskRuns    int
	taskReply   string
	taskPrompt  string
	lastPrompt  string
	files       []string
	reactions   []string
	dir         string
}

func (f *fakeTrigger) reacted() []string {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	return append([]string(nil), f.reactions...)
}

func (f *fakeTrigger) counts() (runs, classifies int, sent []string) {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	return f.runs, f.classifies, append([]string(nil), f.sent...)
}

// newTestTrigger writes a configuration with a 1 second silence window. With
// classifier, the rule has a classifier prompt file.
func newTestTrigger(t *testing.T, role, reply, verdict string, classifier bool, extraRule ...string) *fakeTrigger {
	t.Helper()
	dir := t.TempDir()
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	prompt := filepath.Join(dir, "prompt.md")
	os.WriteFile(prompt, []byte("instructions"), 0644)
	classifierLine := ""
	if classifier {
		cp := filepath.Join(dir, "classifier.md")
		os.WriteFile(cp, []byte("classifier instructions"), 0644)
		classifierLine = `,"classifier_prompt_file":"` + filepath.ToSlash(cp) + `"`
	}
	cfg := `{"role":"` + role + `","owner_name":"Michael","reply_prefix":"🤖 Claude:",
		"debounce_seconds":1,"fallback_delay_seconds":1,
		"rules":[{"chat_jid":"` + testChat + `","contact_name":"Lisa","keywords":["Claudio"],
		"workdir":"` + filepath.ToSlash(dir) + `","prompt_file":"` + filepath.ToSlash(prompt) + `"` + classifierLine + strings.Join(extraRule, "") + `}]}`
	os.WriteFile(filepath.Join(dir, "store", "triggers.json"), []byte(cfg), 0644)

	f := &fakeTrigger{store: store, reply: reply, verdict: verdict, runsStarted: make(chan struct{}, 10), dir: dir}
	f.Trigger = NewTrigger(filepath.Join(dir, "store", "triggers.json"), store, func(chat, text string) error {
		f.fmu.Lock()
		f.sent = append(f.sent, chat+"|"+text)
		f.fmu.Unlock()
		return store.StoreMessage("reply"+time.Now().Format("150405.000000"), chat, "me", text, time.Now(), true,
			"", "", "", "", nil, nil, nil, 0)
	}, t.Logf)
	f.runner = func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
		f.runsStarted <- struct{}{}
		if f.runGate != nil {
			<-f.runGate
		}
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.runs++
		f.lastPrompt = prompt
		return f.reply, nil
	}
	f.classifier = func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.classifies++
		return f.verdict, nil
	}
	f.taskRunner = func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.taskRuns++
		f.taskPrompt = prompt
		return f.taskReply, nil
	}
	f.sendFile = func(chat, path string) error {
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.files = append(f.files, chat+"|"+filepath.Base(path))
		return nil
	}
	f.react = func(chat, id string, fromMe bool, emoji string) error {
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.reactions = append(f.reactions, id+":"+emoji)
		return nil
	}
	f.sleep = func(time.Duration) {}
	return f
}

// stored puts a message in the store without handing it to the trigger.
func (f *fakeTrigger) stored(t *testing.T, id, content string, at time.Time, fromMe bool) {
	t.Helper()
	f.store.StoreChat(testChat, "Lisa", at)
	if err := f.store.StoreMessage(id, testChat, "x", content, at, fromMe, "", "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
}

// message stores a message and hands it to the trigger, as the bridge does.
func (f *fakeTrigger) message(t *testing.T, id, content string, at time.Time, fromMe bool) {
	t.Helper()
	f.stored(t, id, content, at, fromMe)
	f.OnMessage(testChat, id, content, "", "", at, fromMe)
}

func (f *fakeTrigger) prompt() string {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	return f.lastPrompt
}

func TestKeywordAnswersAtOnce(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Hai 3 giorni.", "NO", true)
	f.message(t, "a", "Claudio quanto tempo ho?", time.Now(), false)

	select {
	case <-f.runsStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("a keyword must start the run at once, not after the silence window")
	}
	time.Sleep(100 * time.Millisecond)
	runs, classifies, sent := f.counts()
	if runs != 1 || classifies != 0 || len(sent) != 1 || sent[0] != testChat+"|🤖 Claude: Hai 3 giorni." {
		t.Fatalf("runs = %d, classifies = %d, sent = %v", runs, classifies, sent)
	}
	if prompt := f.prompt(); !strings.Contains(prompt, calledByNameNote) {
		t.Errorf("a run started by a keyword is not told it was called by name:\n%s", prompt)
	}
}

func TestEachKeywordDuringARunGetsItsOwnRun(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio quanto tempo ho?", now, false)
	<-f.runsStarted // the first run is going
	f.message(t, "b", "Claudio e per la 104?", now, false)
	f.message(t, "c", "Claudio rispondi", now, false)
	f.OnMessage("other@lid", "z", "Claudio", "", "", now, false)
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}

	time.Sleep(200 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 3 || len(sent) != 3 {
		t.Fatalf("runs = %d, sent = %v; want one run for each message", runs, sent)
	}
}

func TestTriggerSendsNothingOnNoReply(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "NO_REPLY", "NO", false)
	f.message(t, "a", "c'è Claudio il collega", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 1 || len(sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; want a run and no reply", runs, sent)
	}
}

func TestBatchWaitsForSilenceThenAsksTheClassifier(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Decide il dirigente.", "YES", true)
	now := time.Now()
	f.message(t, "a", "Se lunedì manda dal 21 al 24", now, false)
	time.Sleep(600 * time.Millisecond)
	f.message(t, "b", "chi decide questo?", now.Add(600*time.Millisecond), false)

	// 1.2 s after the first message the window was pushed back by the second.
	time.Sleep(600 * time.Millisecond)
	if runs, classifies, _ := f.counts(); runs != 0 || classifies != 0 {
		t.Fatalf("runs = %d, classifies = %d before the chat was silent", runs, classifies)
	}
	time.Sleep(700 * time.Millisecond)
	runs, classifies, sent := f.counts()
	if classifies != 1 || runs != 1 || len(sent) != 1 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; want one classifier call, one run, one reply", runs, classifies, sent)
	}
	if prompt := f.prompt(); !strings.Contains(prompt, notCalledByNameNote) {
		t.Errorf("a run started by the filter is told it was called by name:\n%s", prompt)
	}
}

func TestBatchStaysQuietWhenTheClassifierSaysNo(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "risposta", "NO", true)
	f.message(t, "a", "Il 24 la scuola è chiusa", time.Now(), false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, sent := f.counts(); classifies != 1 || runs != 0 || len(sent) != 0 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; want only the classifier", runs, classifies, sent)
	}
}

func TestOnlyTheContactOpensABatch(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "risposta", "YES", true)
	f.message(t, "a", "arrivato ora idraulico", time.Now(), true)
	f.message(t, "b", "🤖 Claude: vecchia risposta", time.Now(), true)
	f.message(t, "c", "domanda di tre minuti fa", time.Now().Add(-3*time.Minute), false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, _ := f.counts(); runs != 0 || classifies != 0 {
		t.Fatalf("runs = %d, classifies = %d; the owner's messages, our replies and old messages open no batch", runs, classifies)
	}
}

func TestNoClassifierPromptMeansKeywordsOnly(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "risposta", "YES", false)
	f.message(t, "a", "quanti giorni ho?", time.Now(), false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, _ := f.counts(); runs != 0 || classifies != 0 {
		t.Fatalf("runs = %d, classifies = %d; want nothing without a classifier prompt", runs, classifies)
	}
}

func TestAKeywordTakesOverAWaitingBatch(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "risposta", "YES", true)
	now := time.Now()
	f.message(t, "a", "ho una domanda", now, false)
	f.message(t, "b", "Claudio quanti giorni ho?", now, false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, sent := f.counts(); runs != 1 || classifies != 0 || len(sent) != 1 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; want only the keyword run", runs, classifies, sent)
	}
}

func TestTriggerFallbackStaysQuietWhenThePrimaryAnswered(t *testing.T) {
	f := newTestTrigger(t, RoleFallback, "risposta doppia", "YES", false)
	now := time.Now()
	f.stored(t, "b", "🤖 Claude: risposta", now.Add(time.Second), true)
	f.message(t, "a", "Claudio?", now, false)

	time.Sleep(300 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 0 || len(sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; the fallback must not run when the primary answered", runs, sent)
	}
}

func TestTriggerFallbackAnswersWhenThePrimaryIsSilent(t *testing.T) {
	f := newTestTrigger(t, RoleFallback, "risposta", "YES", false)
	now := time.Now()
	// An older reply of ours must not count as an answer to the new message.
	f.stored(t, "old", "🤖 Claude: vecchia", now.Add(-time.Hour), true)
	f.message(t, "a", "Claudio?", now, false)

	time.Sleep(300 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 1 || len(sent) != 1 {
		t.Fatalf("runs = %d, sent = %v; want the fallback to answer", runs, sent)
	}
}

func TestFallbackSeesItsOwnEarlierReply(t *testing.T) {
	// 18/12 15:27: a fallback answered twice because the reply it had sent
	// itself was never stored on its own device. The send now stores it, and
	// the second run, which decides, finds it in the conversation.
	f := newTestTrigger(t, RoleFallback, "risposta", "YES", false)
	f.runGate = make(chan struct{}, 2)
	now := time.Now()
	f.message(t, "a", "Claudio?", now.Add(-2*time.Second), false)
	<-f.runsStarted
	f.message(t, "b", "adesso sto collegando Claudio", now.Add(-time.Second), true)
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.fmu.Lock()
	f.reply = NoReplyMarker
	f.fmu.Unlock()
	f.runGate <- struct{}{}

	time.Sleep(300 * time.Millisecond)
	runs, _, sent := f.counts()
	if runs != 2 || len(sent) != 1 {
		t.Fatalf("runs = %d, sent = %v; want the second message judged by a run of its own", runs, sent)
	}
	if p := f.prompt(); !strings.Contains(p, "Claude (you): risposta") || !strings.Contains(p, ">> ") || !strings.Contains(p, AlreadyDoneMarker) {
		t.Errorf("the second run does not see the first reply:\n%s", p)
	}
}

func TestAFallbackLeavesAQueuedMessageToAPrimaryThatIsAlive(t *testing.T) {
	f := newTestTrigger(t, RoleFallback, "risposta doppia", "YES", false)
	gate := make(chan struct{})
	f.sleep = func(time.Duration) { <-gate }
	now := time.Now()
	f.message(t, "a", "Claudio uno", now.Add(-2*time.Second), false)
	f.message(t, "b", "Claudio due", now.Add(-time.Second), false)
	f.stored(t, "r", "🤖 Claude: risposta", now, true)
	gate <- struct{}{}
	gate <- struct{}{} // the second message waits the whole delay too
	time.Sleep(200 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 0 || len(sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; want nothing", runs, sent)
	}
}

func TestTriggerOffAndMissingConfigDoNothing(t *testing.T) {
	f := newTestTrigger(t, RoleOff, "x", "YES", true)
	now := time.Now()
	f.message(t, "a", "Claudio?", now, false)

	os.Remove(f.path)
	f.message(t, "b", "Claudio?", now, false)

	time.Sleep(1200 * time.Millisecond)
	if runs, classifies, sent := f.counts(); runs != 0 || classifies != 0 || len(sent) != 0 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; want nothing", runs, classifies, sent)
	}
}

func TestParseRunOutput(t *testing.T) {
	out := ParseRunOutput("Ok, la preparo.\n\nATTACH: documenti/a.pdf\n**attach:** `documenti/b c.pdf`\nTASK: congedo Emily 07/01\nfine")
	if out.Text != "Ok, la preparo.\n\nfine" {
		t.Errorf("text = %q", out.Text)
	}
	if strings.Join(out.Attachments, "|") != "documenti/a.pdf|documenti/b c.pdf" {
		t.Errorf("attachments = %q", out.Attachments)
	}
	if out.Task != "congedo Emily 07/01" {
		t.Errorf("task = %q", out.Task)
	}
	if out := ParseRunOutput("TASK: uno\nTASK: due"); out.Task != "uno; then: due" {
		t.Errorf("two task lines = %q, want both kept", out.Task)
	}
	if out := ParseRunOutput("Ti spiego il TASK: no, questa riga è testo"); out.Task != "" || out.Text == "" {
		t.Errorf("a directive word inside a line must stay text: %+v", out)
	}
}

func TestResolveAttachmentStaysInsideTheWorkdir(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "documenti"), 0755)
	os.MkdirAll(filepath.Join(root, ".git"), 0755)
	os.WriteFile(filepath.Join(root, "documenti", "a.pdf"), []byte("pdf"), 0644)
	os.WriteFile(filepath.Join(root, "documenti", "big.pdf"), make([]byte, 2048), 0644)
	os.WriteFile(filepath.Join(root, ".git", "config"), []byte("x"), 0644)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(outside, []byte("x"), 0644)

	if p, err := ResolveAttachment(root, "documenti/a.pdf", 1024); err != nil || filepath.Base(p) != "a.pdf" {
		t.Errorf("a file of the workdir must resolve: %q %v", p, err)
	}
	for _, bad := range []string{"documenti/big.pdf", "documenti/missing.pdf", ".git/config", "../secret.txt", outside, "documenti", "documenti/../../x"} {
		if _, err := ResolveAttachment(root, bad, 1024); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestTaskArgsAreRequiredWithATaskPrompt(t *testing.T) {
	_, err := ParseTriggerConfig([]byte(`{"reply_prefix":"x","rules":[{"chat_jid":"a","keywords":["k"],"workdir":".","prompt_file":"p","task_prompt_file":"t"}]}`))
	if err == nil {
		t.Error("a task prompt without task_args must be refused")
	}
}

func TestAYesAfterOurQuestionSkipsTheClassifier(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Ok, la preparo.", "NO", true)
	now := time.Now()
	f.stored(t, "q", "🤖 Claude: Congedo per Emily dal 07/01 al 09/01. Confermi?", now.Add(-2*time.Minute), true)
	f.message(t, "a", "sì", now, false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, sent := f.counts(); runs != 1 || classifies != 0 || len(sent) != 1 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; a reply to our question must go straight to the run", runs, classifies, sent)
	}
}

func TestAnOldReplyDoesNotOpenTheFollowup(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "risposta", "NO", true)
	now := time.Now()
	f.stored(t, "q", "🤖 Claude: Confermi?", now.Add(-time.Hour), true)
	f.message(t, "a", "sì", now, false)
	time.Sleep(1300 * time.Millisecond)
	if runs, classifies, _ := f.counts(); runs != 0 || classifies != 1 {
		t.Fatalf("runs = %d, classifies = %d; an hour-old reply must leave the message to the classifier", runs, classifies)
	}
}

func TestATaskRunsAndSendsItsAnswerAndFiles(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Ok, la preparo.\nTASK: congedo Emily 07/01-09/01", "NO", false,
		`,"task_prompt_file":"task.md","task_args":["-p"]`)
	os.WriteFile(filepath.Join(f.dir, "task.md"), []byte("task instructions"), 0644)
	os.MkdirAll(filepath.Join(f.dir, "documenti"), 0755)
	os.WriteFile(filepath.Join(f.dir, "documenti", "domanda.pdf"), []byte("pdf"), 0644)
	f.taskReply = "Fatto, la bozza è nella tua casella.\nATTACH: documenti/domanda.pdf\nATTACH: ../fuori.pdf\nTASK: un'altra"

	f.message(t, "a", "Claudio sì, confermo", time.Now(), false)
	time.Sleep(400 * time.Millisecond)
	f.fmu.Lock()
	defer f.fmu.Unlock()
	if f.taskRuns != 1 {
		t.Fatalf("task runs = %d, want 1", f.taskRuns)
	}
	if !strings.Contains(f.taskPrompt, "task instructions") || !strings.Contains(f.taskPrompt, "congedo Emily 07/01-09/01") {
		t.Errorf("task prompt lacks the instructions or the task:\n%s", f.taskPrompt)
	}
	want := []string{testChat + "|🤖 Claude: Ok, la preparo.", testChat + "|🤖 Claude: Fatto, la bozza è nella tua casella."}
	if strings.Join(f.sent, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent = %q, want %q", f.sent, want)
	}
	if len(f.files) != 1 || f.files[0] != testChat+"|domanda.pdf" {
		t.Errorf("files = %v; want only the file inside the workdir", f.files)
	}
}

func TestATaskNeedsATaskPrompt(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Ok.\nTASK: congedo", "NO", false)
	f.message(t, "a", "Claudio sì", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	f.fmu.Lock()
	defer f.fmu.Unlock()
	if f.taskRuns != 0 || len(f.sent) != 1 {
		t.Fatalf("task runs = %d, sent = %v; without task_prompt_file only the text goes out", f.taskRuns, f.sent)
	}
}

func TestTranscribeSendsTheFileAndReadsTheText(t *testing.T) {
	var gotModel, gotLang, gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		gotModel, gotLang = r.FormValue("model"), r.FormValue("language")
		if f, _, err := r.FormFile("file"); err == nil {
			data, _ := io.ReadAll(f)
			gotFile = string(data)
		}
		w.Write([]byte(`{"text":"  Claudio, quanti giorni ho?  "}`))
	}))
	defer srv.Close()
	audio := filepath.Join(t.TempDir(), "voice.ogg")
	os.WriteFile(audio, []byte("OGG"), 0644)
	cfg := &TriggerConfig{TranscribeURL: srv.URL, TranscribeModel: "m", TranscribeLanguage: "it"}

	text, err := Transcribe(context.Background(), cfg, audio)
	if err != nil || text != "Claudio, quanti giorni ho?" {
		t.Fatalf("text = %q, err = %v", text, err)
	}
	if gotModel != "m" || gotLang != "it" || gotFile != "OGG" {
		t.Errorf("model = %q, language = %q, file = %q", gotModel, gotLang, gotFile)
	}
}

func TestAVoiceNoteIsTranscribedAndItsKeywordAnswersAtOnce(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Hai 3 giorni.", "NO", true)
	// Turn transcription on.
	cfgPath := f.path
	data, _ := os.ReadFile(cfgPath)
	os.WriteFile(cfgPath, []byte(strings.Replace(string(data), `"debounce_seconds":1,`, `"debounce_seconds":1,"transcribe_url":"http://x",`, 1)), 0644)
	f.fetchMedia = func(chat, id string) (string, error) { return "voice.ogg", nil }
	f.transcribe = func(ctx context.Context, cfg *TriggerConfig, path string) (string, error) {
		return "Claudio quanti giorni di congedo ho?", nil
	}
	now := time.Now()
	f.store.StoreChat(testChat, "Lisa", now)
	f.store.StoreMessage("v", testChat, "x", "", now, false, "audio", "", "", "", nil, nil, nil, 0)
	f.OnMessage(testChat, "v", "", "audio", "", now, false)

	time.Sleep(400 * time.Millisecond)
	runs, classifies, sent := f.counts()
	if runs != 1 || classifies != 0 || len(sent) != 1 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; the transcript's keyword must answer at once", runs, classifies, sent)
	}
	stored, _ := f.store.GetMessages(testChat, 10)
	transcript := ""
	for _, m := range stored {
		if m.ID == "v" {
			transcript = m.Content
		}
	}
	if transcript != "Claudio quanti giorni di congedo ho?" {
		t.Errorf("the transcript must be stored as the message text, got %q", transcript)
	}
	f.fmu.Lock()
	defer f.fmu.Unlock()
	if !strings.Contains(f.lastPrompt, "Lisa: [audio] Claudio quanti giorni di congedo ho?") {
		t.Errorf("the prompt must show the transcript:\n%s", f.lastPrompt)
	}
}

func TestPhotosReachTheRunAsReadablePaths(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Vedo il contratto.", "NO", false)
	f.fetchMedia = func(chat, id string) (string, error) {
		if id == "old" {
			return "", os.ErrNotExist
		}
		return `C:\media\image_` + id + `.jpg`, nil
	}
	now := time.Now()
	f.store.StoreChat(testChat, "Lisa", now)
	f.store.StoreMessage("old", testChat, "x", "", now.Add(-time.Hour), false, "image", "", "", "", nil, nil, nil, 0)
	f.store.StoreMessage("p", testChat, "x", "il contratto", now.Add(-time.Second), false, "image", "", "", "", nil, nil, nil, 0)
	f.message(t, "a", "Claudio leggi la foto", now, false)

	time.Sleep(300 * time.Millisecond)
	f.fmu.Lock()
	defer f.fmu.Unlock()
	for _, want := range []string{`Lisa: [image C:\media\image_p.jpg] il contratto`, "Lisa: [image (not available)]", "open the path with the Read tool"} {
		if !strings.Contains(f.lastPrompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, f.lastPrompt)
		}
	}
}

func TestAReplyIsAcknowledgedThenMarkedDone(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Hai 3 giorni.", "NO", false)
	f.message(t, "a", "Claudio quanto tempo ho?", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	if got := strings.Join(f.reacted(), " "); got != "a:👀 a:✅" {
		t.Fatalf("reactions = %q, want the eyes then the check mark on the message", got)
	}
}

func TestNoReplyTakesTheReactionBack(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "NO_REPLY", "NO", false)
	f.message(t, "a", "c'è Claudio il collega", time.Now(), false)
	time.Sleep(300 * time.Millisecond)
	if got := strings.Join(f.reacted(), " "); got != "a:👀 a:" {
		t.Fatalf("reactions = %q, want the eyes then none", got)
	}
}

func TestTheClassifierSayingNoLeavesNoReaction(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "x", "NO", true)
	f.message(t, "a", "domani piove", time.Now(), false)
	time.Sleep(1500 * time.Millisecond)
	if got := f.reacted(); len(got) != 0 {
		t.Fatalf("reactions = %v, want none", got)
	}
}

func TestTheBatchReactsToItsLatestMessage(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Decide il dirigente.", "YES", true)
	now := time.Now()
	f.message(t, "a", "Se lunedì manda dal 21 al 24", now, false)
	f.message(t, "b", "chi decide questo?", now, false)
	time.Sleep(1500 * time.Millisecond)
	if got := strings.Join(f.reacted(), " "); got != "b:👀 b:✅" {
		t.Fatalf("reactions = %q, want them on the batch's latest message", got)
	}
}

func TestALongRunSendsTheWorkingNotice(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Fatto.", "NO", false)
	path := filepath.Join(f.dir, "store", "triggers.json")
	cfg, _ := os.ReadFile(path)
	cfg = []byte(strings.Replace(string(cfg), `{"role"`, `{"working_text":"ci sto lavorando","working_after_seconds":1,"role"`, 1))
	os.WriteFile(path, cfg, 0644)
	future := time.Now().Add(time.Second)
	os.Chtimes(path, future, future)

	f.runGate = make(chan struct{})
	f.message(t, "a", "Claudio fammi la domanda", time.Now(), false)
	<-f.runsStarted
	time.Sleep(1300 * time.Millisecond)
	f.runGate <- struct{}{}
	time.Sleep(200 * time.Millisecond)
	_, _, sent := f.counts()
	if len(sent) != 2 || sent[0] != testChat+"|🤖 Claude: ci sto lavorando" || sent[1] != testChat+"|🤖 Claude: Fatto." {
		t.Fatalf("sent = %v, want the working notice and then the reply", sent)
	}
}

func TestAQuickRunSendsNoWorkingNotice(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Fatto.", "NO", false)
	path := filepath.Join(f.dir, "store", "triggers.json")
	cfg, _ := os.ReadFile(path)
	cfg = []byte(strings.Replace(string(cfg), `{"role"`, `{"working_text":"ci sto lavorando","working_after_seconds":1,"role"`, 1))
	os.WriteFile(path, cfg, 0644)
	future := time.Now().Add(time.Second)
	os.Chtimes(path, future, future)

	f.message(t, "a", "Claudio fammi la domanda", time.Now(), false)
	time.Sleep(1300 * time.Millisecond)
	if _, _, sent := f.counts(); len(sent) != 1 {
		t.Fatalf("sent = %v, want only the reply", sent)
	}
}

func TestAReplyToOurMessageAnswersAtOnce(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Perfetto.", "NO", false)
	now := time.Now()
	f.stored(t, "ours", "🤖 Claude: Ti preparo la bozza?", now.Add(-time.Hour), true)
	f.stored(t, "michael", "ci vediamo dopo", now.Add(-time.Hour), true)
	f.stored(t, "q", "sì grazie", now, false)
	f.OnMessage(testChat, "q", "sì grazie", "", "ours", now, false)

	select {
	case <-f.runsStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("a Reply to one of our messages must start the run at once")
	}
	time.Sleep(100 * time.Millisecond)
	if prompt := f.prompt(); !strings.Contains(prompt, calledByNameNote) {
		t.Errorf("a Reply to us is not treated as being called:\n%s", prompt)
	}
	if got := strings.Join(f.reacted(), " "); got != "q:👀 q:✅" {
		t.Errorf("reactions = %q, want the usual feedback on the Reply", got)
	}

	f.stored(t, "r", "e domani?", now, false)
	f.OnMessage(testChat, "r", "e domani?", "", "michael", now, false)
	time.Sleep(1300 * time.Millisecond)
	if runs, _, _ := f.counts(); runs != 1 {
		t.Fatalf("runs = %d; a Reply to Michael's own message must not start a run", runs)
	}
}

func TestWithoutAFilterAFollowUpStillGetsAnAnswer(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Bene!", "NO", false)
	now := time.Now()
	f.stored(t, "ours", "🤖 Claude: Ora ti resta solo da mandarla", now.Add(-time.Minute), true)
	f.message(t, "a", "Già mandata", now, false)
	time.Sleep(1500 * time.Millisecond)
	runs, classifies, sent := f.counts()
	if runs != 1 || classifies != 0 || len(sent) != 1 {
		t.Fatalf("runs = %d, classifies = %d, sent = %v; want one run without the filter", runs, classifies, sent)
	}
	if prompt := f.prompt(); !strings.Contains(prompt, notCalledByNameNote) {
		t.Errorf("a follow-up is told it was called by name:\n%s", prompt)
	}
}

// waitReactions waits until the reactions are exactly want, in any order
// within each space-separated group, and in the order of the groups.
func (f *fakeTrigger) waitReactions(t *testing.T, want ...string) {
	t.Helper()
	normal := func(got []string) string {
		var out []string
		for _, g := range want {
			n := len(strings.Fields(g))
			if n > len(got) {
				n = len(got)
			}
			part := append([]string(nil), got[:n]...)
			sort.Strings(part)
			out = append(out, strings.Join(part, " "))
			got = got[n:]
		}
		return strings.Join(append(out, got...), " | ")
	}
	var sorted []string
	for _, g := range want {
		part := strings.Fields(g)
		sort.Strings(part)
		sorted = append(sorted, strings.Join(part, " "))
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := f.reacted()
		if normal(got) == strings.Join(sorted, " | ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reactions = %v, want %v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOnlyTheMessageBeingHandledShowsProgress(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio quanto tempo ho?", now, false)
	<-f.runsStarted
	f.waitReactions(t, "a:👀")
	f.message(t, "b", "Claudio e per la 104?", now, false)
	f.waitReactions(t, "a:👀", "b:⏳") // at once, while the first run is still going
	f.message(t, "c", "Claudio rispondi", now, true)
	f.waitReactions(t, "a:👀", "b:⏳", "c:⏳")

	f.runGate <- struct{}{}
	<-f.runsStarted
	f.waitReactions(t, "a:👀", "b:⏳", "c:⏳", "a:✅", "b:👀")
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.waitReactions(t, "a:👀", "b:⏳", "c:⏳", "a:✅", "b:👀", "b:✅", "c:👀")
	if p := f.prompt(); !strings.Contains(p, ">> ["+now.Format("02/01 15:04")+"] Lisa: Claudio e per la 104?") ||
		!strings.Contains(p, "++ ["+now.Format("02/01 15:04")+"] Michael: Claudio rispondi") ||
		!strings.Contains(p, "   ["+now.Format("02/01 15:04")+"] Lisa: Claudio quanto tempo ho?") ||
		!strings.Contains(p, queuedNote) {
		t.Errorf("the run is not told which message is its own and which waits:\n%s", p)
	}
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "c:⏳", "a:✅", "b:👀", "b:✅", "c:👀", "c:✅")

	// Nothing is left over: the next message is taken on at once.
	time.Sleep(50 * time.Millisecond)
	f.message(t, "e", "Claudio ci sei?", time.Now(), false)
	<-f.runsStarted
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "c:⏳", "a:✅", "b:👀", "b:✅", "c:👀", "c:✅", "e:👀", "e:✅")
	if p := f.prompt(); strings.Contains(p, queuedNote) || strings.Contains(p, AlreadyDoneMarker) {
		t.Errorf("a run with no queue is told about one:\n%s", p)
	}
}

// withTasks gives the rule a task prompt; each task waits for a value from gate.
func (f *fakeTrigger) withTasks(t *testing.T) (started chan string, gate chan struct{}) {
	t.Helper()
	path := filepath.Join(f.dir, "store", "triggers.json")
	cfg, _ := os.ReadFile(path)
	prompt := filepath.ToSlash(filepath.Join(f.dir, "prompt.md"))
	os.WriteFile(path, []byte(strings.Replace(string(cfg), `"prompt_file"`, `"task_prompt_file":"`+prompt+`","task_args":["-p"],"prompt_file"`, 1)), 0644)
	started, gate = make(chan string), make(chan struct{})
	f.taskRunner = func(_ context.Context, _ *TriggerConfig, _ *TriggerRule, prompt string) (string, error) {
		started <- prompt
		<-gate
		return "Fatto", nil
	}
	return started, gate
}

func TestTwoTasksAskedDuringARunAreBothDone(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "", "NO", false)
	started, gate := f.withTasks(t)
	f.runner = func(_ context.Context, _ *TriggerConfig, _ *TriggerRule, prompt string) (string, error) {
		for _, line := range strings.Split(prompt, "\n") {
			if strings.HasPrefix(line, ">> ") {
				return "Ok\nTASK: " + line[strings.LastIndex(line, " ")+1:], nil
			}
		}
		return NoReplyMarker, nil
	}
	now := time.Now()
	f.message(t, "a", "Claudio prepara uno", now, false)
	first := <-started
	f.message(t, "b", "Claudio prepara due", now, false)
	f.message(t, "c", "Claudio prepara tre", now, false)
	gate <- struct{}{}
	second := <-started
	gate <- struct{}{}
	third := <-started
	gate <- struct{}{}
	for i, p := range []string{first, second, third} {
		if want := "agreed it: " + []string{"uno", "due", "tre"}[i] + "\n"; !strings.Contains(p, want) {
			t.Errorf("task %d lacks %q:\n%s", i, want, p)
		}
	}
	if !strings.Contains(second, "++ ["+now.Format("02/01 15:04")+"] Lisa: Claudio prepara tre") || strings.Contains(third, "++ [") {
		t.Errorf("the task run is not told what waits in the queue:\n%s\n---\n%s", second, third)
	}
	f.waitReactions(t, "a:👀", "b:⏳ c:⏳", "a:✅", "b:👀", "b:✅", "c:👀", "c:✅")
}

func TestARequestSplitOverSeveralMessagesIsOneTurn(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio prepara il congedo", now, false)
	f.message(t, "m", "io esco", now, true) // the owner's, in between
	f.message(t, "c", "per Emily", now.Add(time.Second), false)
	f.message(t, "d", "dal 7 al 9", now.Add(2*time.Second), false)
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:✅", "b:👀", "b:✅")
	p := f.prompt()
	for _, want := range []string{"Lisa: Claudio prepara il congedo", "Lisa: per Emily", "Lisa: dal 7 al 9"} {
		if i := strings.Index(p, want); i < 0 || !strings.HasPrefix(p[strings.LastIndex(p[:i], "\n")+1:], ">> ") {
			t.Errorf("%q is not marked as part of the turn:\n%s", want, p)
		}
	}
	time.Sleep(1300 * time.Millisecond)
	if runs, _, _ := f.counts(); runs != 2 {
		t.Fatalf("runs = %d, want no run of their own for the pieces", runs)
	}
}

func TestAnAnswerToOurQuestionDoesNotJoinTheQueuedRequest(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Per Emily dal 7 al 9?\nTASK: x", "NO", false)
	started, gate := f.withTasks(t)
	f.message(t, "a", "Claudio prepara il congedo", time.Now(), false)
	<-started
	base := time.Now()
	f.message(t, "b", "Claudio che tempo fa?", base, false)
	f.stored(t, "r0", "🤖 Claude: Per Emily?", base.Add(10*time.Millisecond), true)
	f.message(t, "c", "sì", base.Add(20*time.Millisecond), false)
	f.waitReactions(t, "a:👀", "b:⏳ c:⏳") // two turns
	time.Sleep(1200 * time.Millisecond)
	f.fmu.Lock()
	f.reply = "ok"
	f.fmu.Unlock()
	gate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳ c:⏳", "a:✅", "b:👀", "b:✅", "c:👀", "c:✅")
}

func TestAKeywordDoesNotSwallowAWaitingAnswer(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	now := time.Now()
	f.stored(t, "r", "🤖 Claude: Confermi?", now.Add(-time.Minute), true)
	f.message(t, "a", "sì confermo", now, false)
	f.message(t, "b", "Claudio e poi che tempo fa?", now, false)
	f.waitReactions(t, "b:⏳ a:👀 a:✅", "b:👀", "b:✅")
	if runs, _, sent := f.counts(); runs != 2 || len(sent) != 2 {
		t.Fatalf("runs = %d, sent = %v; want the answer and the new request handled apart", runs, sent)
	}
}

func TestAWaitingMessageAlreadyCoveredIsMarkedDoneWithoutText(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio allora?", now, false)
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.fmu.Lock()
	f.reply = "`ALREADY_DONE`"
	f.fmu.Unlock()
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:✅", "b:👀", "b:✅")
	if _, _, sent := f.counts(); len(sent) != 1 {
		t.Fatalf("sent = %v, want only the first answer", sent)
	}
}

func TestATurnFindsItsMessageBehindALongConversation(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio la domanda nascosta", now.Add(time.Second), false)
	for i := 0; i < 45; i++ {
		f.stored(t, "x"+strconv.Itoa(i), "chiacchiere", now.Add(time.Duration(i+2)*time.Second), true)
	}
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:✅", "b:👀", "b:✅")
	if p := f.prompt(); !strings.Contains(p, "Lisa: Claudio la domanda nascosta") {
		t.Errorf("the turn's own message is missing from the prompt:\n%s", p)
	}
}

func TestAWaitingMessageNotForUsLosesTheHourglass(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "NO_REPLY", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio il collega", now, false)
	<-f.runsStarted
	f.message(t, "b", "sempre Claudio", now, false)
	f.waitReactions(t, "a:👀", "b:⏳")
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:", "b:👀", "b:")
}

func TestTurningTheTriggerOffTakesTheHourglassBack(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio due", now, false)
	f.waitReactions(t, "a:👀", "b:⏳")
	path := filepath.Join(f.dir, "store", "triggers.json")
	cfg, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(cfg), `"role":"primary"`, `"role":"off"`, 1)), 0644)
	os.Chtimes(path, now.Add(time.Minute), now.Add(time.Minute))
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:✅", "b:")
}

func TestAFollowUpDuringATaskShowsItIsWaiting(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "Ok, la preparo\nTASK: domanda", "NO", false)
	taskStarted, taskGate := f.withTasks(t)
	f.message(t, "a", "Claudio prepara la domanda", time.Now(), false)
	<-taskStarted
	time.Sleep(20 * time.Millisecond)
	f.message(t, "m", "io esco", time.Now(), true) // the owner's message is no follow-up
	f.message(t, "b", "anzi, dal 7 al 9", time.Now(), false)
	f.waitReactions(t, "a:👀", "b:⏳")
	time.Sleep(1200 * time.Millisecond) // the batch is due and queued behind the task
	f.fmu.Lock()
	f.reply = "Va bene"
	f.fmu.Unlock()
	taskGate <- struct{}{}
	f.waitReactions(t, "a:👀", "b:⏳", "a:✅", "b:👀", "b:✅")
}

func TestAFallbackNeverShowsTheHourglass(t *testing.T) {
	f := newTestTrigger(t, RoleFallback, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio due", now, false)
	time.Sleep(100 * time.Millisecond)
	for _, r := range f.reacted() {
		if strings.HasSuffix(r, "⏳") || strings.HasPrefix(r, "b:") {
			t.Fatalf("reactions = %v, want no sign on b from the fallback", f.reacted())
		}
	}
	f.runGate <- struct{}{}
}

func TestTheHourglassIsAlwaysSentBeforeTheEyes(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	record := f.react
	slow := make(chan struct{})
	f.react = func(chat, id string, fromMe bool, emoji string) error {
		if emoji == "⏳" {
			<-slow
		}
		return record(chat, id, fromMe, emoji)
	}
	now := time.Now()
	f.message(t, "a", "Claudio uno", now, false)
	<-f.runsStarted
	f.message(t, "b", "Claudio due", now, false)
	f.runGate <- struct{}{} // the first run ends with the hourglass still on its way
	time.Sleep(100 * time.Millisecond)
	close(slow)
	<-f.runsStarted
	f.runGate <- struct{}{}
	f.waitReactions(t, "a:👀", "a:✅", "b:⏳", "b:👀", "b:✅")
}
