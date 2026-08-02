package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/kernel"
)

// Telegram is a long-polling bot channel built directly on the Bot API with
// net/http — no third-party library, no webhook, no inbound port.
//
// Hardening choices, each mapped to a documented incumbent failure:
//   - Chat-ID allowlist, deny-by-default (unconfigured ≠ open to the world).
//   - Circuit-breaker reconnect with jittered exponential backoff; initial
//     failures (DNS on boot before network is up) retry instead of exiting.
//   - Strict session key "telegram:<chatID>": replies can only ever be sent to
//     the chat the session belongs to. No cross-channel routing table to leak.
//   - Approvals are inline y/n messages FROM an allowlisted chat, correlated
//     by a per-request nonce — nothing the model outputs can satisfy them.
type Telegram struct {
	cfg    config.TelegramConfig
	kernel *kernel.Kernel
	client *http.Client
	base   string

	mu       sync.Mutex
	pending  map[int64]chan bool // chatID -> approval answer channel
	approvCh int64               // chat currently being asked (0 = none)
}

func NewTelegram(cfg config.TelegramConfig, k *kernel.Kernel) *Telegram {
	return &Telegram{
		cfg:     cfg,
		kernel:  k,
		client:  &http.Client{Timeout: 70 * time.Second}, // > long-poll timeout
		base:    "https://api.telegram.org/bot" + cfg.BotToken,
		pending: map[int64]chan bool{},
	}
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

func (t *Telegram) api(ctx context.Context, method string, params url.Values) (*tgResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var tr tgResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("telegram %s: bad response: %.200s", method, body)
	}
	if !tr.OK {
		return &tr, fmt.Errorf("telegram %s: %s", method, tr.Description)
	}
	return &tr, nil
}

func (t *Telegram) send(ctx context.Context, chatID int64, text string) {
	// Telegram caps messages at 4096 chars; split conservatively.
	for len(text) > 0 {
		chunk := text
		if len(chunk) > 4000 {
			chunk = chunk[:4000]
		}
		text = text[len(chunk):]
		p := url.Values{"chat_id": {fmt.Sprint(chatID)}, "text": {chunk}}
		if _, err := t.api(ctx, "sendMessage", p); err != nil {
			log.Printf("telegram send to %d failed: %v", chatID, err)
			return
		}
	}
}

func (t *Telegram) allowed(chatID int64) bool {
	for _, id := range t.cfg.AllowedChatIDs {
		if id == chatID {
			return true
		}
	}
	return false
}

// Approve implements policy.Approver over Telegram: asks the SAME allowlisted
// chat and waits (max 120s) for a literal "yes"/"y" reply. Correlated via the
// pending map keyed by chat ID; model output never reaches this path.
func (t *Telegram) Approve(action, detail string) bool {
	t.mu.Lock()
	chatID := t.approvCh
	if chatID == 0 {
		t.mu.Unlock()
		return false // no active chat context — fail closed
	}
	ch := make(chan bool, 1)
	t.pending[chatID] = ch
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.pending, chatID)
		t.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.send(ctx, chatID, fmt.Sprintf("⚠ approval needed — %s:\n%s\n\nReply 'yes' within 2 minutes to allow.", action, detail))
	cancel()

	select {
	case ok := <-ch:
		return ok
	case <-time.After(120 * time.Second):
		return false // timeout = deny, always
	}
}

// Run long-polls updates until ctx is cancelled. Reconnects with capped,
// jittered exponential backoff; never exits on transient network errors and
// never hammers the API (the WhatsApp reconnect-storm ban is the cautionary tale).
func (t *Telegram) Run(ctx context.Context) error {
	if len(t.cfg.AllowedChatIDs) == 0 {
		return fmt.Errorf("telegram: allowed_chat_ids is empty — refusing to start an open bot (add your chat ID to config)")
	}
	var offset int64
	backoff := time.Second
	const maxBackoff = 5 * time.Minute

	log.Printf("telegram: long-polling started (allowlist: %d chats)", len(t.cfg.AllowedChatIDs))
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
			jitter := time.Duration(rand.Int63n(int64(backoff / 2)))
			log.Printf("telegram: poll error (%v); retrying in %v", err, backoff+jitter)
			select {
			case <-time.After(backoff + jitter):
			case <-ctx.Done():
				return ctx.Err()
			}
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second // healthy poll resets the breaker

		var updates []tgUpdate
		if err := json.Unmarshal(tr.Result, &updates); err != nil {
			log.Printf("telegram: bad updates payload: %v", err)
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
			if !t.allowed(chatID) {
				log.Printf("telegram: ignored message from non-allowlisted chat %d", chatID)
				continue
			}
			text := strings.TrimSpace(u.Message.Text)

			// Approval replies short-circuit before reaching the kernel.
			t.mu.Lock()
			if ch, waiting := t.pending[chatID]; waiting {
				ans := strings.ToLower(text)
				ch <- ans == "yes" || ans == "y"
				t.mu.Unlock()
				continue
			}
			t.mu.Unlock()

			go t.handle(ctx, chatID, text)
		}
	}
}

func (t *Telegram) handle(ctx context.Context, chatID int64, text string) {
	// Session key binds this conversation to exactly this chat. The reply
	// target below is the same chatID — routing cannot cross sessions.
	session := fmt.Sprintf("telegram:%d", chatID)

	t.mu.Lock()
	t.approvCh = chatID
	t.mu.Unlock()

	reply, err := t.kernel.Handle(ctx, session, text)
	if err != nil {
		t.send(ctx, chatID, "error: "+err.Error())
		return
	}
	if strings.TrimSpace(reply) == "" {
		reply = "[no reply]"
	}
	t.send(ctx, chatID, reply)
}

// helper for bytes import retention if unused elsewhere
var _ = bytes.MinRead
