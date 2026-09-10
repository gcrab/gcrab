package channel

import (
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

// Allowlisting a GROUP chat must not silently promote every member of that
// group to operator — and to approver, since approvals are answered in-chat.
// Without an explicit sender allowlist, a group must fail closed. A PRIVATE
// chat is different: the chat id already identifies exactly one human.
func TestGroupRequiresSenderAllowlist(t *testing.T) {
	tg := NewTelegram(config.TelegramConfig{AllowedChatIDs: []int64{100}}, nil, "")

	// Private chat, no sender allowlist: the chat allowlist is a sufficient gate.
	if !tg.senderAllowed(42, "private") {
		t.Error("private chat with no sender allowlist must be allowed")
	}
	// Group chats, no sender allowlist: fail closed.
	for _, ct := range []string{"group", "supergroup", "channel"} {
		if tg.senderAllowed(42, ct) {
			t.Errorf("%s chat with no sender allowlist must be REFUSED — it would make every member an operator", ct)
		}
	}
}

// With an explicit sender allowlist, only listed users pass — in any chat type.
func TestSenderAllowlistEnforcedInGroups(t *testing.T) {
	tg := NewTelegram(config.TelegramConfig{
		AllowedChatIDs: []int64{100},
		AllowedUserIDs: []int64{7},
	}, nil, "")

	if !tg.senderAllowed(7, "supergroup") {
		t.Error("allowlisted user must pass in a group")
	}
	if tg.senderAllowed(8, "supergroup") {
		t.Error("non-allowlisted user must be refused in a group")
	}
	if tg.senderAllowed(8, "private") {
		t.Error("an explicit sender allowlist must apply in private chats too")
	}
	if !tg.senderAllowed(7, "private") {
		t.Error("allowlisted user must pass in private")
	}
}
