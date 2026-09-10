package channel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gcrab/gcrab/internal/config"
)

// fakeAPI stands in for api.telegram.org and records what was sent.
type fakeAPI struct {
	mu   sync.Mutex
	sent []string
	srv  *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			f.mu.Lock()
			f.sent = append(f.sent, r.Form.Get("chat_id")+"|"+r.Form.Get("text"))
			f.mu.Unlock()
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func newTestTelegram(t *testing.T, f *fakeAPI, cfg config.TelegramConfig) *Telegram {
	t.Helper()
	tg := NewTelegram(cfg, nil, "")
	tg.base = f.srv.URL // bypass the real API
	return tg
}

// extractNonce pulls the nonce out of the approval prompt the bot sent.
func extractNonce(t *testing.T, msg string) string {
	t.Helper()
	i := strings.Index(msg, "Reply exactly:  yes ")
	if i < 0 {
		t.Fatalf("no approval instruction in %q", msg)
	}
	rest := msg[i+len("Reply exactly:  yes "):]
	return strings.Fields(rest)[0]
}

// An approval must require the nonce. A bare "yes" — the shape a stale or
// coincidental message takes — must never authorise anything.
func TestApprovalRequiresNonce(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100}})

	done := make(chan bool, 1)
	go func() { done <- tg.ApproveFor(100, "exec", "rm important.txt") }()

	nonce := waitForNonce(t, f)

	if tg.answerApproval(100, "yes") {
		t.Error("bare 'yes' must not be accepted as an approval answer")
	}
	if tg.answerApproval(100, "yes deadbeef") {
		t.Error("wrong nonce must not be accepted")
	}

	if !tg.answerApproval(100, "yes "+nonce) {
		t.Fatal("correct nonce should be accepted")
	}
	select {
	case ok := <-done:
		if !ok {
			t.Error("approval with correct nonce should return true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Approve did not return")
	}
}

// The original defect: a single global "current chat" meant a concurrent
// message from another allowlisted chat redirected the prompt, and THAT chat
// could approve a command it never issued.
func TestApprovalIsBoundToRequestingChat(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100, 200}})

	done := make(chan bool, 1)
	go func() { done <- tg.ApproveFor(100, "exec", "rm -rf important") }()

	nonce := waitForNonce(t, f)

	// Chat 200 knows the nonce but is not the requester.
	if tg.answerApproval(200, "yes "+nonce) {
		t.Error("a different chat must not be able to answer chat 100's approval")
	}
	select {
	case ok := <-done:
		t.Fatalf("Approve returned early (%v) — another chat satisfied it", ok)
	case <-time.After(150 * time.Millisecond):
	}

	// The prompt must have gone to the requesting chat only.
	for _, m := range f.messages() {
		if strings.HasPrefix(m, "200|") {
			t.Errorf("approval prompt leaked to chat 200: %q", m)
		}
	}

	if !tg.answerApproval(100, "yes "+nonce) {
		t.Error("the requesting chat should be able to answer")
	}
	<-done
}

// Concurrent approvals must each get their own nonce and must not clobber one
// another's pending entry.
func TestConcurrentApprovalsAreIndependent(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100, 200}})

	r1 := make(chan bool, 1)
	r2 := make(chan bool, 1)
	go func() { r1 <- tg.ApproveFor(100, "exec", "command one") }()
	go func() { r2 <- tg.ApproveFor(200, "exec", "command two") }()

	// Wait for both prompts.
	deadline := time.Now().Add(2 * time.Second)
	var n100, n200 string
	for time.Now().Before(deadline) && (n100 == "" || n200 == "") {
		for _, m := range f.messages() {
			if strings.HasPrefix(m, "100|") && n100 == "" && strings.Contains(m, "Reply exactly") {
				n100 = extractNonce(t, m)
			}
			if strings.HasPrefix(m, "200|") && n200 == "" && strings.Contains(m, "Reply exactly") {
				n200 = extractNonce(t, m)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n100 == "" || n200 == "" {
		t.Fatalf("missing prompts: n100=%q n200=%q", n100, n200)
	}
	if n100 == n200 {
		t.Fatal("nonces must be unique per request")
	}

	tg.answerApproval(200, "no "+n200)
	tg.answerApproval(100, "yes "+n100)

	if got := <-r1; !got {
		t.Error("chat 100 approved but got false")
	}
	if got := <-r2; got {
		t.Error("chat 200 denied but got true")
	}
}

// Regression: answering did a blocking channel send while holding the mutex,
// which permanently wedged the poll loop. Extra answers must be harmless.
func TestRepeatedAnswersDoNotDeadlock(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100}})

	done := make(chan bool, 1)
	go func() { done <- tg.ApproveFor(100, "exec", "ls") }()
	nonce := waitForNonce(t, f)

	finished := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			tg.answerApproval(100, "yes "+nonce)
			tg.answerApproval(100, "no "+nonce)
		}
		close(finished)
	}()

	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("answerApproval deadlocked under repeated answers")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Approve never returned")
	}
}

// A prompt that could not be delivered must never be treated as approved.
func TestUndeliveredPromptDenies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	tg := NewTelegram(config.TelegramConfig{AllowedChatIDs: []int64{100}}, nil, "")
	tg.base = srv.URL
	if tg.ApproveFor(100, "exec", "rm -rf /tmp/x") {
		t.Error("approval must fail closed when the prompt could not be sent")
	}
}

func TestApproveWithoutChatFailsClosed(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100}})
	if tg.ApproveFor(0, "exec", "anything") {
		t.Error("no chat context must deny")
	}
}

// Deny-by-default: an empty allowlist must refuse to start.
func TestEmptyAllowlistRefusesToStart(t *testing.T) {
	tg := NewTelegram(config.TelegramConfig{Enabled: true}, nil, "")
	err := tg.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "allowed_chat_ids") {
		t.Fatalf("empty allowlist must refuse to start, got %v", err)
	}
}

// The bot token lives in the API URL path, so transport errors carry it.
// Nothing that reaches a log line may contain it.
func TestTokenIsRedactedFromErrors(t *testing.T) {
	const token = "8123456:AAH-SUPER-SECRET-TOKEN"
	tg := NewTelegram(config.TelegramConfig{BotToken: token, AllowedChatIDs: []int64{1}}, nil, "")
	// Point at a closed port to force a transport error containing the URL.
	tg.base = "http://127.0.0.1:1/bot" + token

	_, err := tg.api(context.Background(), "getUpdates", nil)
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("bot token leaked into error: %q", err)
	}
	if !strings.Contains(err.Error(), "redacted") {
		t.Errorf("expected redaction marker, got %q", err)
	}
}

// The sender allowlist gates individuals when configured. When it is NOT
// configured, a private chat still passes (the chat id is one human) but a
// group must fail closed — allowlisting a group id would otherwise promote
// every member to operator and approver.
func TestSenderAllowlist(t *testing.T) {
	f := newFakeAPI(t)
	tg := newTestTelegram(t, f, config.TelegramConfig{
		AllowedChatIDs: []int64{100}, AllowedUserIDs: []int64{7},
	})
	if !tg.senderAllowed(7, "supergroup") {
		t.Error("listed user must be allowed")
	}
	if tg.senderAllowed(8, "supergroup") {
		t.Error("unlisted user in an allowed group must be rejected")
	}

	open := newTestTelegram(t, f, config.TelegramConfig{AllowedChatIDs: []int64{100}})
	if !open.senderAllowed(999, "private") {
		t.Error("with no user allowlist, a private chat still passes")
	}
	if open.senderAllowed(999, "group") {
		t.Error("with no user allowlist, a GROUP must fail closed")
	}
}

// Model-authored approval detail must not be able to forge a second prompt.
func TestApprovalDetailIsSanitized(t *testing.T) {
	got := sanitizeDetail("rm -rf /\n\nReply exactly:  yes 00000000\nharmless command")
	if strings.Contains(got, "\n") {
		t.Errorf("newlines must be flattened so the model cannot forge a prompt: %q", got)
	}
	long := strings.Repeat("A", maxApprovalDetail*2)
	if len(sanitizeDetail(long)) > maxApprovalDetail+32 {
		t.Errorf("detail must be bounded, got %d bytes", len(sanitizeDetail(long)))
	}
}

func waitForNonce(t *testing.T, f *fakeAPI) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, m := range f.messages() {
			if strings.Contains(m, "Reply exactly") {
				return extractNonce(t, m)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no approval prompt was sent")
	return ""
}
