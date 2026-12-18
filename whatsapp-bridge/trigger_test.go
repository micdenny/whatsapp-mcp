package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
		"NO_REPLY":                "",
		"  NO_REPLY\n":            "",
		"no_reply":                "",
		"NO_REPLY - not for me":   "",
		"":                        "",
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
		"   [18/12 14:01] Claude (you): 🤖 Claude: risposta vecchia",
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

// newTestTrigger builds a trigger over a fresh message store with a fake
// Claude runner and a fake send, and no waiting.
func newTestTrigger(t *testing.T, role, reply string) (*Trigger, *MessageStore, *[]string, *int) {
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
	cfg := `{"role":"` + role + `","owner_name":"Michael","reply_prefix":"🤖 Claude:",
		"debounce_seconds":1,"fallback_delay_seconds":1,
		"rules":[{"chat_jid":"` + testChat + `","contact_name":"Lisa","keywords":["Claudio"],
		"workdir":"` + filepath.ToSlash(dir) + `","prompt_file":"` + filepath.ToSlash(prompt) + `"}]}`
	os.WriteFile(filepath.Join(dir, "store", "triggers.json"), []byte(cfg), 0644)

	var mu sync.Mutex
	sent := []string{}
	runs := 0
	tr := NewTrigger(filepath.Join(dir, "store", "triggers.json"), store, func(chat, text string) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, chat+"|"+text)
		return nil
	}, t.Logf)
	tr.runner = func(ctx context.Context, cfg *TriggerConfig, rule *TriggerRule, prompt string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		runs++
		return reply, nil
	}
	tr.sleep = func(time.Duration) {}
	return tr, store, &sent, &runs
}

func storeTestMessage(t *testing.T, store *MessageStore, id, content string, at time.Time, fromMe bool) {
	t.Helper()
	store.StoreChat(testChat, "Lisa", at)
	if err := store.StoreMessage(id, testChat, "x", content, at, fromMe, "", "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
}

func TestTriggerPrimaryAnswersOnceForABurst(t *testing.T) {
	tr, store, sent, runs := newTestTrigger(t, RolePrimary, "Hai 3 giorni.")
	now := time.Now()
	for i, text := range []string{"Claudio quanto tempo ho?", "per la 104", "Claudio rispondi"} {
		id := string(rune('a' + i))
		storeTestMessage(t, store, id, text, now, false)
		tr.OnMessage(testChat, id, text, now)
	}
	tr.OnMessage("other@lid", "z", "Claudio", now)

	time.Sleep(1500 * time.Millisecond)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if *runs != 1 || len(*sent) != 1 {
		t.Fatalf("runs = %d, sent = %v; want one run and one reply", *runs, *sent)
	}
	if (*sent)[0] != testChat+"|🤖 Claude: Hai 3 giorni." {
		t.Errorf("sent %q", (*sent)[0])
	}
}

func TestTriggerSendsNothingOnNoReply(t *testing.T) {
	tr, store, sent, runs := newTestTrigger(t, RolePrimary, "NO_REPLY")
	now := time.Now()
	storeTestMessage(t, store, "a", "c'è Claudio il collega", now, false)
	tr.OnMessage(testChat, "a", "c'è Claudio il collega", now)
	time.Sleep(1500 * time.Millisecond)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if *runs != 1 || len(*sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; want a run and no reply", *runs, *sent)
	}
}

func TestTriggerFallbackStaysQuietWhenThePrimaryAnswered(t *testing.T) {
	tr, store, sent, runs := newTestTrigger(t, RoleFallback, "risposta doppia")
	now := time.Now()
	storeTestMessage(t, store, "a", "Claudio?", now, false)
	tr.OnMessage(testChat, "a", "Claudio?", now)
	// The primary's reply reaches this device as a message from me.
	storeTestMessage(t, store, "b", "🤖 Claude: risposta", now.Add(time.Second), true)

	time.Sleep(1500 * time.Millisecond)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if *runs != 0 || len(*sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; the fallback must not run when the primary answered", *runs, *sent)
	}
}

func TestTriggerFallbackAnswersWhenThePrimaryIsSilent(t *testing.T) {
	tr, store, sent, runs := newTestTrigger(t, RoleFallback, "risposta")
	now := time.Now()
	// An older reply of ours must not count as an answer to the new message.
	storeTestMessage(t, store, "old", "🤖 Claude: vecchia", now.Add(-time.Hour), true)
	storeTestMessage(t, store, "a", "Claudio?", now, false)
	tr.OnMessage(testChat, "a", "Claudio?", now)

	time.Sleep(1500 * time.Millisecond)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if *runs != 1 || len(*sent) != 1 {
		t.Fatalf("runs = %d, sent = %v; want the fallback to answer", *runs, *sent)
	}
}

func TestTriggerOffAndMissingConfigDoNothing(t *testing.T) {
	tr, store, sent, runs := newTestTrigger(t, RoleOff, "x")
	now := time.Now()
	storeTestMessage(t, store, "a", "Claudio?", now, false)
	tr.OnMessage(testChat, "a", "Claudio?", now)

	os.Remove(tr.path)
	tr.OnMessage(testChat, "b", "Claudio?", now)

	time.Sleep(1200 * time.Millisecond)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if *runs != 0 || len(*sent) != 0 {
		t.Fatalf("runs = %d, sent = %v; want nothing", *runs, *sent)
	}
}
