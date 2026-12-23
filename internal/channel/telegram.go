package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/kernel"
)

// Telegram is a long-polling bot channel built directly on the Bot API with
// net/http — no third-party library, no webhook, no inbound port.
//
// Hardening choices, each mapped to a documented failure:
//   - Chat-ID allowlist, deny-by-default (unconfigured ≠ open to the world),
//     PLUS an optional sender allowlist so adding the bot to a group does not
//     silently promote every member to operator.
//   - Circuit-breaker reconnect with jittered exponential backoff, capped
//     including the jitter.
//   - Strict session key "telegram:<chatID>": replies can only ever be sent to
//     the chat the session belongs to.
//   - Approvals are correlated by a per-request NONCE and bound to the
//     originating chat. The reply must quote the nonce, so neither a stale
//     answer, a concurrent request, nor another chat can satisfy one — and
//     nothing the model emits ever reaches this path.
//   - The bot token never appears in a log line: transport errors are redacted
//     before they are formatted (url.Error embeds the full request URL, and the
//     token lives in that URL's path).
type Telegram struct {
	cfg    config.TelegramConfig
	kernel *kernel.Kernel
	client *http.Client
	base   string
	token  string

	mu      sync.Mutex
	pending map[string]*approval // nonce -> waiting request

	spool   *spool // durable inbound queue (nil until Run sets it up)
	dataDir string // where the spool lives
	wg      sync.WaitGroup

	// sendHook, when set, replaces the network send (tests only). Production
	// leaves it nil so all output goes through the real Bot API path.
	sendHook func(ctx context.Context, chatID int64, text string) error
}

type approval struct {
	chatID int64
	ch     chan bool
}

const (
	approvalTimeout   = 120 * time.Second
	maxApprovalDetail = 1500
)

// NewTelegram builds the channel. dataDir is where the durable inbound spool
// lives; pass "" to disable persistence (tests).
func NewTelegram(cfg config.TelegramConfig, k *kernel.Kernel, dataDir string) *Telegram {
	return &Telegram{
		cfg:     cfg,
		kernel:  k,
		client:  &http.Client{Timeout: 70 * time.Second}, // > long-poll timeout
		base:    "https://api.telegram.org/bot" + cfg.BotToken,
		token:   cfg.BotToken,
		pending: map[string]*approval{},
		dataDir: dataDir,
	}
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		From *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

// redact strips the bot token from any string before it can be logged.
func (t *Telegram) redact(s string) string {
	if t.token == "" {
		return s
	}
	return strings.ReplaceAll(s, t.token, "<bot-token-redacted>")
}

// redactErr wraps an error so its message can never carry the token.
func (t *Telegram) redactErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", t.redact(err.Error()))
}

func (t *Telegram) api(ctx context.Context, method string, params url.Values) (*tgResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, t.redactErr(err)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	resp, err := t.client.Do(req)
	if err != nil {
		// url.Error contains the full URL, and the token is in the path.
		return nil, t.redactErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, t.redactErr(err)
	}
	var tr tgResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("telegram %s: bad response: %.200s", method, t.redact(string(body)))
	}
	if !tr.OK {
		return &tr, fmt.Errorf("telegram %s: %s", method, t.redact(tr.Description))
	}
	return &tr, nil
}

func (t *Telegram) send(ctx context.Context, chatID int64, text string) error {
	if t.sendHook != nil {
		return t.sendHook(ctx, chatID, text)
	}
	// Telegram caps messages at 4096 chars; split on rune boundaries so a
	// multi-byte character is never cut in half.
	for len(text) > 0 {
		chunk := text
		if len(chunk) > 4000 {
			cut := 4000
			for cut > 0 && !utf8.RuneStart(chunk[cut]) {
				cut--
			}
			chunk = chunk[:cut]
		}
		text = text[len(chunk):]
		p := url.Values{"chat_id": {fmt.Sprint(chatID)}, "text": {chunk}}
		if _, err := t.api(ctx, "sendMessage", p); err != nil {
			log.Printf("telegram send to %d failed: %v", chatID, err)
			return err
		}
	}
	return nil
}

func (t *Telegram) chatAllowed(chatID int64) bool {
	for _, id := range t.cfg.AllowedChatIDs {
		if id == chatID {
			return true
		}
	}
	return false
}

// senderAllowed enforces the optional per-user allowlist. Without it, adding
// the bot to an allowlisted GROUP makes every member of that group an operator
// — and an approver.
// senderAllowed enforces the optional per-user allowlist.
//
// chatType is the Telegram chat type ("private", "group", "supergroup",
// "channel"). In a PRIVATE chat the chat id already identifies exactly one
// human, so the chat allowlist is a sufficient gate. In a GROUP it is not:
// allowlisting a group id would otherwise promote every current and future
// member to operator — and to approver, since approvals are answered in-chat.
// So a group requires an explicit sender allowlist; without one we fail closed.
func (t *Telegram) senderAllowed(userID int64, chatType string) bool {
	if len(t.cfg.AllowedUserIDs) == 0 {
		return chatType == "" || chatType == "private"
	}
	for _, id := range t.cfg.AllowedUserIDs {
		if id == userID {
			return true
		}
	}
	return false
}

func newNonce() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano()%100000)
	}
	return hex.EncodeToString(b)
}

// ApproveFor implements the chat-scoped approval used by the kernel.
//
// The prompt is sent to the chat that made the request (never to whichever
// chat happened to message most recently), and the answer must quote the
// nonce, so a late "yes" from an earlier request cannot authorise a later one.
func (t *Telegram) ApproveFor(chatID int64, action, detail string) bool {
	if chatID == 0 {
		return false // no chat context — fail closed
	}

	// The detail is model-authored: flatten it so it cannot forge a second,
	// benign-looking prompt inside this one, and refuse outright if it is too
	// long to show in full. Checked before any pending state is created, so an
	// unshowable request never occupies a nonce.
	safe, showable := sanitizeDetail(detail)
	if !showable {
		log.Printf("telegram: approval for %q auto-refused: detail is %d bytes, over the %d-byte prompt limit", action, len(safe), maxApprovalDetail)
		sendCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = t.send(sendCtx, chatID, fmt.Sprintf(
			"\u26d4 approval refused automatically \u2014 %s\n\nThe request is %d bytes, over the %d-byte limit for an approval prompt, so it cannot be shown to you in full.\n\ngcrab refuses instead of showing you a shortened version: approving a command whose tail you cannot see is not consent. The full request is in the event log \u2014 see `gcrab replay`.",
			action, len(safe), maxApprovalDetail))
		cancel()
		return false
	}

	nonce := newNonce()
	a := &approval{chatID: chatID, ch: make(chan bool, 1)}

	t.mu.Lock()
	t.pending[nonce] = a
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		// Delete only OUR entry: keying by nonce means a stale request can no
		// longer remove a live one.
		if cur, ok := t.pending[nonce]; ok && cur == a {
			delete(t.pending, nonce)
		}
		t.mu.Unlock()
	}()

	sendCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	err := t.send(sendCtx, chatID, fmt.Sprintf(
		"⚠ approval needed — %s\n\n%s\n\nReply exactly:  yes %s\n(expires in 2 minutes; anything else denies)",
		action, safe, nonce))
	cancel()
	if err != nil {
		// If the operator never saw the prompt, nothing may be approved.
		log.Printf("telegram: approval prompt to %d failed to send: %v", chatID, err)
		return false
	}

	select {
	case ok := <-a.ch:
		return ok
	case <-time.After(approvalTimeout):
		return false // timeout = deny, always
	}
}

// sanitizeDetail flattens model-authored text used in an operator prompt and
// reports whether it can be shown in full.
//
// ok is false when the flattened text is over maxApprovalDetail. It used to be
// truncated instead, which put the operator in the position of approving a
// command whose tail they could not see — and the tail is exactly where a
// model with something to hide would put it. A prefix that reads as harmless
// is not consent to the whole, so the caller refuses.
//
// Control characters are stripped FIRST and the length is measured after, so
// padding the text with control bytes cannot push a short command over the
// limit (which would otherwise be a cheap way to make approvals unusable).
func sanitizeDetail(s string) (string, bool) {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return s, len(s) <= maxApprovalDetail
}

// answerApproval routes a reply of the form "yes <nonce>" / "no <nonce>" to the
// waiting request. Returns true if the message was consumed as an answer.
//
// The send is non-blocking on a buffered channel and the map entry is removed
// under the same lock, so a second answer can never block the poll loop. The
// previous implementation did a blocking send while holding the mutex, which
// permanently wedged the entire bot.
func (t *Telegram) answerApproval(chatID int64, text string) bool {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) < 2 {
		return false
	}
	var ok bool
	switch fields[0] {
	case "yes", "y", "approve":
		ok = true
	case "no", "n", "deny":
		ok = false
	default:
		return false
	}
	nonce := fields[1]

	t.mu.Lock()
	defer t.mu.Unlock()
	a, found := t.pending[nonce]
	if !found || a.chatID != chatID {
		// Unknown or wrong-chat nonce: not an answer, and never an approval.
		return false
	}
	delete(t.pending, nonce)
	select {
	case a.ch <- ok: // buffered, cap 1 — cannot block
	default:
	}
	return true
}

// Run long-polls updates until ctx is cancelled. Accepted messages are written
// to a durable spool BEFORE being acted on, so nothing is dropped under load or
// lost in a crash; a separate drainer processes the spool in order.
func (t *Telegram) Run(ctx context.Context) error {
	if len(t.cfg.AllowedChatIDs) == 0 {
		return fmt.Errorf("telegram: allowed_chat_ids is empty — refusing to start an open bot (add your chat ID to config)")
	}

	// Durable inbound spool (skipped only in tests with an empty dataDir).
	if t.dataDir != "" {
		sp, err := openSpool(t.dataDir)
		if err != nil {
			return fmt.Errorf("telegram: open spool: %w", err)
		}
		t.spool = sp
		defer sp.close()
	}

	// Drainer: process spooled messages in order, committing after each. On
	// restart it first replays anything the previous run captured but didn't
	// finish.
	drainCtx, stopDrain := context.WithCancel(ctx)
	defer stopDrain()
	t.wg.Add(1)
	go t.drain(drainCtx)

	// Resume the long-poll offset from the last durably-spooled update, so the
	// server never redelivers a message already on disk.
	var offset int64
	if t.spool != nil {
		offset = t.spool.lastSpooled() + 1
	}
	backoff := time.Second
	const maxBackoff = 5 * time.Minute

	log.Printf("telegram: long-polling started (allowlist: %d chats, %d users)",
		len(t.cfg.AllowedChatIDs), len(t.cfg.AllowedUserIDs))
	defer t.wg.Wait() // do not exit while the drainer or a handler is mid-turn

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		p := url.Values{"timeout": {"50"}, "offset": {fmt.Sprint(offset)}, "allowed_updates": {`["message"]`}}
		tr, err := t.api(ctx, "getUpdates", p)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Cap the TOTAL wait including jitter; previously the cap applied
			// to the base only, so real waits overshot it by up to 50%.
			jitter := randDuration(backoff / 2)
			wait := backoff + jitter
			if wait > maxBackoff {
				wait = maxBackoff
			}
			log.Printf("telegram: poll error (%v); retrying in %v", err, wait)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second

		var updates []tgUpdate
		if err := json.Unmarshal(tr.Result, &updates); err != nil {
			log.Printf("telegram: bad updates payload: %v", t.redact(err.Error()))
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message == nil || u.Message.Text == "" {
				continue
			}
			chatID := u.Message.Chat.ID
			if !t.chatAllowed(chatID) {
				log.Printf("telegram: ignored message from non-allowlisted chat %d", chatID)
				continue
			}
			var userID int64
			if u.Message.From != nil {
				userID = u.Message.From.ID
			}
			if !t.senderAllowed(userID, u.Message.Chat.Type) {
				if len(t.cfg.AllowedUserIDs) == 0 {
					log.Printf("telegram: REFUSING %s chat %d — allowlisting a group would make every member an operator and approver; set telegram.allowed_user_ids",
						u.Message.Chat.Type, chatID)
				} else {
					log.Printf("telegram: ignored message from non-allowlisted sender %d in chat %d", userID, chatID)
				}
				continue
			}
			text := strings.TrimSpace(u.Message.Text)
			if text == "" {
				continue // whitespace-only message: nothing to do
			}

			// Approval replies short-circuit before reaching the kernel — they
			// are control messages for a live waiter, not queued work.
			if t.answerApproval(chatID, text) {
				continue
			}

			// Durably capture the message before acting. If the spool write
			// fails, DON'T advance past it — better to retry than to drop.
			if t.spool != nil {
				if err := t.spool.append(spoolItem{UpdateID: u.UpdateID, ChatID: chatID, Text: text}); err != nil {
					log.Printf("telegram: spool append failed (%v); will retry", err)
					offset = u.UpdateID // re-fetch this update next poll
					break
				}
			} else {
				t.handleSpooled(ctx, chatID, text) // no-spool path (tests)
			}
		}
	}
}

// drain processes spooled messages one at a time, in order, committing each
// only after it is fully handled. A crash mid-handle leaves the message
// un-committed, so it is reprocessed on restart (at-least-once) rather than lost.
func (t *Telegram) drain(ctx context.Context) {
	defer t.wg.Done()
	if t.spool == nil {
		return
	}
	for {
		for _, it := range t.spool.pending() {
			select {
			case <-ctx.Done():
				return
			default:
			}
			t.handleSpooled(ctx, it.ChatID, it.Text)
			t.spool.commit()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.spool.notify:
		case <-time.After(2 * time.Second): // safety re-check
		}
	}
}

// handleSpooled runs one message's turn with panic isolation.
func (t *Telegram) handleSpooled(ctx context.Context, chatID int64, text string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("telegram: handler panic for chat %d: %v", chatID, r)
		}
	}()
	t.handle(ctx, chatID, text)
}

func (t *Telegram) handle(ctx context.Context, chatID int64, text string) {
	// Session key binds this conversation to exactly this chat, and the
	// approver below is bound to the same chat — no global "current chat".
	session := fmt.Sprintf("telegram:%d", chatID)
	reply, err := t.kernel.HandleWithApprover(ctx, session, text, chatApprover{t: t, chatID: chatID})
	if err != nil {
		_ = t.send(ctx, chatID, "error: "+t.redact(err.Error()))
		return
	}
	if strings.TrimSpace(reply) == "" {
		reply = "[no reply]"
	}
	_ = t.send(ctx, chatID, reply)
}

// chatApprover binds approvals to one chat for the lifetime of one turn.
type chatApprover struct {
	t      *Telegram
	chatID int64
}

func (c chatApprover) Approve(action, detail string) bool {
	return c.t.ApproveFor(c.chatID, action, detail)
}

func randDuration(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return max / 2
	}
	return time.Duration(n.Int64())
}
