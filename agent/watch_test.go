//go:build testing

package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// watchHarness is a hub watch on a hand-moved clock, with a recorded sender.
type watchHarness struct {
	w    *hubWatch
	at   time.Time
	sent []string
	fail bool
}

func newWatchHarness() *watchHarness {
	h := &watchHarness{at: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	cfg := watchConfig{after: 5 * time.Minute, name: "nas", messageDown: "down {name} {minutes}", messageUp: "up {name} {minutes}"}
	h.w = newHubWatch(cfg, func() time.Time { return h.at }, func(text string) error {
		if h.fail {
			return errors.New("no network")
		}
		h.sent = append(h.sent, text)
		return nil
	})
	return h
}

// pass moves the clock, ticking every minute as run does.
func (h *watchHarness) pass(minutes int) {
	for i := 0; i < minutes; i++ {
		h.at = h.at.Add(time.Minute)
		h.w.tick()
	}
}

func TestHubWatchQuietWhileAsked(t *testing.T) {
	h := newWatchHarness()
	for i := 0; i < 30; i++ {
		h.w.seen()
		h.pass(1)
	}
	assert.Empty(t, h.sent)
}

func TestHubWatchTellsOnceThenRecovery(t *testing.T) {
	h := newWatchHarness()
	h.w.seen()
	h.pass(4)
	assert.Empty(t, h.sent, "under the limit")
	h.pass(1)
	assert.Equal(t, []string{"down nas 5"}, h.sent)
	h.pass(60)
	assert.Len(t, h.sent, 1, "told once, no reminder")
	h.w.seen()
	assert.Len(t, h.sent, 1, "nothing is sent from the request path")
	h.pass(1)
	assert.Equal(t, []string{"down nas 5", "up nas 65"}, h.sent)
	h.w.seen()
	h.pass(3)
	assert.Len(t, h.sent, 2)
}

func TestHubWatchNeverSeenHub(t *testing.T) {
	h := newWatchHarness()
	h.pass(5)
	assert.Equal(t, []string{"down nas 5"}, h.sent, "the clock starts with the agent")
}

func TestHubWatchRetriesAFailedSend(t *testing.T) {
	h := newWatchHarness()
	h.fail = true
	h.pass(8)
	assert.Empty(t, h.sent)
	h.fail = false
	h.pass(1)
	assert.Equal(t, []string{"down nas 9"}, h.sent)
}

func TestHubWatchSilentWhenNothingGotOut(t *testing.T) {
	h := newWatchHarness()
	h.fail = true
	h.pass(8) // down, never told
	h.w.seen()
	h.fail = false
	h.pass(3)
	assert.Empty(t, h.sent, "a silence nobody was told about ends silently")
}

func TestHubWatchRecoveryRetried(t *testing.T) {
	h := newWatchHarness()
	h.pass(5)
	require.Len(t, h.sent, 1)
	h.w.seen()
	h.fail = true
	h.pass(2)
	h.fail = false
	h.w.seen()
	h.pass(1)
	assert.Equal(t, []string{"down nas 5", "up nas 5"}, h.sent)
}

func TestHubWatchNilIsOff(t *testing.T) {
	var w *hubWatch
	assert.NotPanics(t, func() { w.seen() })
}

func TestWatchConfigFromEnv(t *testing.T) {
	for _, k := range []string{"WATCH_AFTER", "WATCH_NAME", "WATCH_MESSAGE_DOWN", "WATCH_MESSAGE_UP", "WATCH_TELEGRAM_TOKEN", "WATCH_TELEGRAM_CHAT"} {
		t.Setenv("INFRARR_AGENT_"+k, "")
	}
	cfg := watchConfigFromEnv()
	assert.Equal(t, 5*time.Minute, cfg.after)
	assert.NotEmpty(t, cfg.name)
	assert.Contains(t, cfg.messageDown, "{name}")
	assert.Nil(t, hubWatchFromEnv(), "off without a token and a chat")

	t.Setenv("INFRARR_AGENT_WATCH_AFTER", "30s")
	assert.Equal(t, 2*time.Minute, watchConfigFromEnv().after, "raised to the minimum")
	t.Setenv("INFRARR_AGENT_WATCH_AFTER", "soon")
	assert.Equal(t, 5*time.Minute, watchConfigFromEnv().after)
	t.Setenv("INFRARR_AGENT_WATCH_AFTER", "10m")
	t.Setenv("INFRARR_AGENT_WATCH_NAME", "NAS")
	t.Setenv("INFRARR_AGENT_WATCH_MESSAGE_DOWN", "bas")
	cfg = watchConfigFromEnv()
	assert.Equal(t, 10*time.Minute, cfg.after)
	assert.Equal(t, "NAS", cfg.name)
	assert.Equal(t, "bas", cfg.messageDown)

	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_TOKEN", "123:abc")
	assert.Nil(t, hubWatchFromEnv(), "a token without a chat is not enough")
	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_CHAT", "42")
	assert.NotNil(t, hubWatchFromEnv())
}

func TestTelegramSender(t *testing.T) {
	const token = "123456:secret-token"
	var path, chat, text string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = r.ParseForm()
		chat, text = r.PostForm.Get("chat_id"), r.PostForm.Get("text")
		w.WriteHeader(status)
	}))
	send := telegramSender(srv.URL, token, "42", srv.Client())
	require.NoError(t, send("hello"))
	assert.Equal(t, "/bot"+token+"/sendMessage", path)
	assert.Equal(t, "42", chat)
	assert.Equal(t, "hello", text)

	status = http.StatusUnauthorized
	err := send("hello")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), token)

	srv.Close()
	err = send("hello")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), token, "a transport error names the URL: the token is cut out")
}

func TestHubWatchSeesAnSSHSession(t *testing.T) {
	// On, with a token nothing will use: no message is due within the test.
	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_TOKEN", "0:unused")
	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_CHAT", "0")
	t.Setenv("INFRARR_AGENT_WATCH_AFTER", "")
	signer := newTestSigner(t)
	ra := startTestAgent(t, signer.PublicKey())
	require.NotNil(t, ra.hubWatch)

	lastSeen := func() time.Time {
		ra.hubWatch.mu.Lock()
		defer ra.hubWatch.mu.Unlock()
		return ra.hubWatch.lastSeen
	}
	before := lastSeen()
	time.Sleep(5 * time.Millisecond)
	resp := sshRequest(t, ra.addr, signer, common.GetCapabilities)
	require.Empty(t, resp.Error)
	assert.True(t, lastSeen().After(before), "a session of the hub is a sign of life")
}

func TestHubWatchOffByDefault(t *testing.T) {
	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_TOKEN", "")
	t.Setenv("INFRARR_AGENT_WATCH_TELEGRAM_CHAT", "")
	signer := newTestSigner(t)
	ra := startTestAgent(t, signer.PublicKey())
	assert.Nil(t, ra.hubWatch)
	assert.Empty(t, sshRequest(t, ra.addr, signer, common.GetCapabilities).Error)
}
