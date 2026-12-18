package main

import (
	"context"
	"os"
	"path/filepath"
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
	prompt := BuildPrompt(cfg, rule, "INSTRUCTIONS", messages, base.Add(2*time.Minute))

	for _, want := range []string{
		"INSTRUCTIONS",
		"   [18/12 14:00] Michael: ciao",
		"   [18/12 14:01] Claude (you): risposta vecchia",
		">> [18/12 14:02] Lisa: Claudio quanti giorni ho?",
		">> [18/12 14:03] Lisa: [image]",
		"Claude, Coso, Claudio, Claudiano",
		NoReplyMarker,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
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
}

func (f *fakeTrigger) counts() (runs, classifies int, sent []string) {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	return f.runs, f.classifies, append([]string(nil), f.sent...)
}

// newTestTrigger writes a configuration with a 1 second silence window. With
// classifier, the rule has a classifier prompt file.
func newTestTrigger(t *testing.T, role, reply, verdict string, classifier bool) *fakeTrigger {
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
		"workdir":"` + filepath.ToSlash(dir) + `","prompt_file":"` + filepath.ToSlash(prompt) + `"` + classifierLine + `}]}`
	os.WriteFile(filepath.Join(dir, "store", "triggers.json"), []byte(cfg), 0644)

	f := &fakeTrigger{store: store, reply: reply, verdict: verdict, runsStarted: make(chan struct{}, 10)}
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
		return f.reply, nil
	}
	f.classifier = func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
		f.fmu.Lock()
		defer f.fmu.Unlock()
		f.classifies++
		return f.verdict, nil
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
	f.OnMessage(testChat, id, content, at, fromMe)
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
}

func TestKeywordsDuringARunQueueOneMoreRun(t *testing.T) {
	f := newTestTrigger(t, RolePrimary, "ok", "NO", false)
	f.runGate = make(chan struct{})
	now := time.Now()
	f.message(t, "a", "Claudio quanto tempo ho?", now, false)
	<-f.runsStarted // the first run is going
	f.message(t, "b", "Claudio e per la 104?", now, false)
	f.message(t, "c", "Claudio rispondi", now, false)
	f.OnMessage("other@lid", "z", "Claudio", now, false)
	f.runGate <- struct{}{}
	<-f.runsStarted
	f.runGate <- struct{}{}

	time.Sleep(200 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 2 || len(sent) != 2 {
		t.Fatalf("runs = %d, sent = %v; want the first run and one more for the keywords that came during it", runs, sent)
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
	// itself was never stored on its own device. The send now stores it.
	f := newTestTrigger(t, RoleFallback, "risposta", "YES", false)
	f.runGate = make(chan struct{}, 2)
	now := time.Now()
	f.message(t, "a", "Claudio?", now.Add(-2*time.Second), false)
	<-f.runsStarted
	f.message(t, "b", "adesso sto collegando Claudio", now.Add(-time.Second), true)
	f.runGate <- struct{}{}

	time.Sleep(300 * time.Millisecond)
	if runs, _, sent := f.counts(); runs != 1 || len(sent) != 1 {
		t.Fatalf("runs = %d, sent = %v; the second run must see the first reply and stay quiet", runs, sent)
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
