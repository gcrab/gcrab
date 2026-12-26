package migrate

import (
	"strings"
	"testing"
)

func assertTelegramRedacted(t *testing.T, text, token string) {
	t.Helper()
	out, found := redactCredentials(text)
	if strings.Contains(out, token) || found["telegram bot token"] != 1 {
		t.Errorf("token not redacted: %q %v", out, found)
	}
}

// Fake tokens are built at run time so secret scanners do not flag the source.
func TestRedactTelegramTokenInBotURL(t *testing.T) {
	token := "123456789:AA" + strings.Repeat("b", 33)
	assertTelegramRedacted(t, "https://api.telegram.org/bot"+token+"/getMe", token)
}

func TestRedactTelegramTokenAfterUnderscore(t *testing.T) {
	token := "123456789:AA" + strings.Repeat("b", 33)
	assertTelegramRedacted(t, "TOKEN_"+token, token)
}

func TestRedactTelegramTokenEndingInHyphen(t *testing.T) {
	token := "123456789:AA" + strings.Repeat("b", 32) + "-"
	assertTelegramRedacted(t, "token "+token+" end", token)
}
