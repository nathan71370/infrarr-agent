package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/agent/utils"
)

// Hub watch: the hub asks this agent something at every poll. When it stops
// asking, the hub or its machine may be down, and nothing there can say so.
// With the watch on, the agent says it itself, once, by Telegram, and says
// when the hub asks again. Nothing else is ever sent, and the state lives in
// memory only.
const (
	watchDefaultAfter   = 5 * time.Minute
	watchMinAfter       = 2 * time.Minute
	watchTickInterval   = time.Minute
	watchSendTimeout    = 10 * time.Second
	watchTelegramAPI    = "https://api.telegram.org"
	watchDefaultDown    = "Infrarr has not asked {name} anything for {minutes} min: the hub or its machine may be down."
	watchDefaultUp      = "Infrarr is asking {name} again (silent for {minutes} min)."
	watchMaxMessageSize = 1000
)

// watchConfig is the hub watch's settings.
type watchConfig struct {
	after       time.Duration // silence that counts as "hub gone"
	name        string        // how this machine is named in the messages
	messageDown string
	messageUp   string
}

// hubWatch tracks when the hub last asked something and tells of a silence.
type hubWatch struct {
	cfg  watchConfig
	now  func() time.Time
	send func(text string) error

	mu       sync.Mutex
	lastSeen time.Time
	down     bool // the silence passed the limit
	downSent bool // and the owner was told
	// upMinutes is the length of a silence that was told and is over; -1 when
	// there is no such message to send.
	upMinutes int
}

func newHubWatch(cfg watchConfig, now func() time.Time, send func(text string) error) *hubWatch {
	return &hubWatch{cfg: cfg, now: now, send: send, lastSeen: now(), upMinutes: -1}
}

// seen records a sign of life of the hub. Safe on a nil watch (watch off).
func (w *hubWatch) seen() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if w.down {
		// A silence nobody was told about ends silently.
		if w.downSent {
			w.upMinutes = minutesBetween(w.lastSeen, now)
		}
		w.down, w.downSent = false, false
	}
	w.lastSeen = now
}

// tick sends what is due: the end of a told silence, then a new silence. A
// message that cannot be sent stays due for the next tick. Called from one
// goroutine.
func (w *hubWatch) tick() {
	w.mu.Lock()
	now := w.now()
	if !w.down && now.Sub(w.lastSeen) >= w.cfg.after {
		w.down, w.downSent = true, false
	}
	upMinutes := w.upMinutes
	sendDown := w.down && !w.downSent
	silentSince := w.lastSeen
	w.mu.Unlock()

	if upMinutes >= 0 {
		if err := w.send(w.message(w.cfg.messageUp, upMinutes)); err != nil {
			slog.Warn("Hub watch: message not sent, will retry", "err", err)
			return // keep the order: the recovery first
		}
		w.mu.Lock()
		if w.upMinutes == upMinutes {
			w.upMinutes = -1
		}
		w.mu.Unlock()
	}
	if sendDown {
		if err := w.send(w.message(w.cfg.messageDown, minutesBetween(silentSince, now))); err != nil {
			slog.Warn("Hub watch: message not sent, will retry", "err", err)
			return
		}
		w.mu.Lock()
		// Only if the same silence still runs: the hub may have asked meanwhile.
		if w.down && w.lastSeen.Equal(silentSince) {
			w.downSent = true
		} else if w.upMinutes < 0 {
			// The message left while the hub was coming back: say it is back.
			w.upMinutes = minutesBetween(silentSince, w.lastSeen)
		}
		w.mu.Unlock()
	}
}

// run ticks until ctx is done.
func (w *hubWatch) run(ctx context.Context) {
	ticker := time.NewTicker(watchTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick()
		}
	}
}

func (w *hubWatch) message(template string, minutes int) string {
	text := strings.NewReplacer("{name}", w.cfg.name, "{minutes}", strconv.Itoa(minutes)).Replace(template)
	if runes := []rune(text); len(runes) > watchMaxMessageSize {
		text = string(runes[:watchMaxMessageSize])
	}
	return text
}

func minutesBetween(from, to time.Time) int {
	if to.Before(from) {
		return 0
	}
	return int(to.Sub(from) / time.Minute)
}

// hubWatchFromEnv builds the watch from the settings, or returns nil when
// WATCH_TELEGRAM_TOKEN or WATCH_TELEGRAM_CHAT is missing (watch off).
func hubWatchFromEnv() *hubWatch {
	token, _ := utils.GetEnv("WATCH_TELEGRAM_TOKEN")
	chat, _ := utils.GetEnv("WATCH_TELEGRAM_CHAT")
	token, chat = strings.TrimSpace(token), strings.TrimSpace(chat)
	if token == "" || chat == "" {
		if token != "" || chat != "" {
			slog.Warn("Hub watch off: both WATCH_TELEGRAM_TOKEN and WATCH_TELEGRAM_CHAT are needed")
		}
		return nil
	}
	cfg := watchConfigFromEnv()
	slog.Info("Hub watch on", "after", cfg.after.String(), "name", cfg.name)
	return newHubWatch(cfg, time.Now, telegramSender(watchTelegramAPI, token, chat, &http.Client{
		Timeout: watchSendTimeout,
		// Messages are minutes or days apart: a kept connection is stale by the
		// next one, and a POST on it fails instead of being retried.
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true},
	}))
}

// watchConfigFromEnv reads WATCH_AFTER, WATCH_NAME, WATCH_MESSAGE_DOWN and
// WATCH_MESSAGE_UP, with their defaults.
func watchConfigFromEnv() watchConfig {
	cfg := watchConfig{after: watchDefaultAfter, messageDown: watchDefaultDown, messageUp: watchDefaultUp}
	if raw, _ := utils.GetEnv("WATCH_AFTER"); strings.TrimSpace(raw) != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(raw)); err != nil {
			slog.Warn("WATCH_AFTER ignored: not a duration such as 5m", "value", raw)
		} else if d < watchMinAfter {
			slog.Warn("WATCH_AFTER raised to its minimum", "value", raw, "minimum", watchMinAfter.String())
			cfg.after = watchMinAfter
		} else {
			cfg.after = d
		}
	}
	if name, _ := utils.GetEnv("WATCH_NAME"); strings.TrimSpace(name) != "" {
		cfg.name = strings.TrimSpace(name)
	} else if host, err := os.Hostname(); err == nil && host != "" {
		cfg.name = host
	} else {
		cfg.name = "this machine"
	}
	if text, _ := utils.GetEnv("WATCH_MESSAGE_DOWN"); strings.TrimSpace(text) != "" {
		cfg.messageDown = text
	}
	if text, _ := utils.GetEnv("WATCH_MESSAGE_UP"); strings.TrimSpace(text) != "" {
		cfg.messageUp = text
	}
	return cfg
}

// telegramSender returns a function that sends one message to one chat. Its
// errors never carry the token (it is part of the request URL).
func telegramSender(baseURL, token, chat string, client *http.Client) func(text string) error {
	endpoint := baseURL + "/bot" + token + "/sendMessage"
	return func(text string) error {
		resp, err := client.PostForm(endpoint, url.Values{"chat_id": {chat}, "text": {text}})
		if err != nil {
			var urlErr *url.Error
			if errors.As(err, &urlErr) && urlErr.Err != nil {
				err = urlErr.Err
			}
			return fmt.Errorf("telegram: %s", strings.ReplaceAll(err.Error(), token, "<token>"))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("telegram: status %d", resp.StatusCode)
		}
		return nil
	}
}
