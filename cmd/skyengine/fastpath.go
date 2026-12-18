package main

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Shared deterministic fast paths for local voice + phone voice. These avoid
// slow model loops for instant commands (open URL) and conversational

func stripVoiceFillers(low string) string {
	fillers := []string{
		"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ",
		"can you ", "could you ", "would you ", "please ", "just ", "go ahead and ", "i want you to ", "go and ", "also ", "now ",
	}
	low = strings.TrimSpace(low)
	for changed := true; changed; {
		changed = false
		for _, f := range fillers {
			if strings.HasPrefix(low, f) {
				low = strings.TrimSpace(strings.TrimPrefix(low, f))
				changed = true
			}
		}
	}
	return low
}

// tryDeterministicOpen handles "open x.com", "go to x.com", "open a new tab
// and go to x.com" instantly, independent of the live Skydive session.
func tryDeterministicOpen(prompt string) (string, bool) {
	low := strings.ToLower(strings.TrimSpace(prompt))
	low = stripGreetingPrefix(low)
	low = stripVoiceFillers(strings.TrimSpace(low))
	low = strings.Trim(low, ".!? ")
	dom := extractOpenDomain(low)
	if dom == "" {
		return "", false
	}
	u := "https://" + dom
	app := "Brave Browser"
	for _, cand := range []struct{ key, app string }{{"chrome", "Google Chrome"}, {"safari", "Safari"}, {"firefox", "Firefox"}, {"brave", "Brave Browser"}} {
		if strings.Contains(low, cand.key) {
			app = cand.app
			break
		}
	}
	var oerr error
	if _, sterr := os.Stat("/Applications/" + app + ".app"); sterr == nil {
		oerr = exec.Command("open", "-a", app, u).Run()
		if oerr != nil {
			oerr = exec.Command("open", u).Run()
		}
	} else {
		oerr = exec.Command("open", u).Run()
	}
	if oerr != nil {
		return "", false
	}
	appendLog(dcPath, "url_open: "+u+" app="+app)
	return "Opened " + dom + ".", true
}

// tryFastSmalltalk answers greetings/acks/filler-only fragments in <1ms
// instead of spending 5-10 seconds in a screen-reading agent loop.
func tryFastSmalltalk(prompt string) (string, bool) {
	raw := strings.ToLower(strings.TrimSpace(prompt))
	raw = strings.Join(strings.Fields(strings.ReplaceAll(raw, ",", " ")), " ")
	raw = strings.Trim(raw, ".!? ")
	low := stripGreetingPrefix(raw)
	low = stripVoiceFillers(low)
	low = strings.Join(strings.Fields(strings.ReplaceAll(low, ",", " ")), " ")
	low = strings.Trim(low, ".!? ")
	answer := func(t string) (string, bool) {
		switch t {
		case "thank you", "thanks", "thanks a lot", "thank you so much", "thanks so much", "cheers", "thx", "appreciate it", "many thanks", "thank you thank you":
			return "Anytime.", true
		case "hello", "hi", "hey", "hello skydive", "hi skydive", "hey skydive", "hello divebar", "hi divebar", "hey divebar", "hello there", "hi there", "hey there", "good morning", "morning", "good evening":
			return "Hey — I'm here.", true
		case "yeah", "yes", "yep", "yup", "ok", "okay", "alright", "all right", "sure", "cool", "got it", "i see", "right", "sounds good", "perfect", "great", "nice", "yes yes", "yeah yeah":
			return "Yep — I'm here.", true
		case "how are you", "how are you doing", "how's it going", "how are you today":
			return "Doing well — what do you need?", true
		case "who are you", "what are you", "are you there", "you there", "you with me":
			return "I'm here — Skydive's listening.", true
		case "what's up", "whats up", "wassup", "sup":
			return "Not much — what do you need?", true
		}
		return "", false
	}
	if a, ok := answer(raw); ok {
		return a, true
	}
	if low != raw && low != "" {
		if a, ok := answer(low); ok {
			return a, true
		}
	}
	words := strings.Fields(low)
	if len(words) > 0 && len(words) <= 6 {
		filler := map[string]bool{
			"bro": true, "i": true, "and": true, "um": true, "uh": true, "like": true, "you": true, "know": true,
			"so": true, "yeah": true, "hmm": true, "the": true, "a": true, "to": true, "it": true, "is": true,
			"am": true, "are": true, "but": true, "just": true, "oh": true, "well": true, "wait": true, "man": true,
			"dude": true, "hey": true, "okay": true, "ok": true, "right": true,
		}
		all := true
		for _, w := range words {
			if !filler[w] {
				all = false
				break
			}
		}
		if all {
			return "I'm here — go ahead.", true
		}
	}
	if len(words) > 0 && len(words) <= 4 {
		ack := map[string]bool{
			"yeah": true, "yes": true, "yep": true, "yup": true, "ok": true, "okay": true,
			"alright": true, "all": true, "right": true, "sure": true, "cool": true, "got": true,
			"it": true, "great": true, "nice": true, "perfect": true, "sounds": true, "good": true,
		}
		allAck := true
		for _, w := range words {
			if !ack[w] {
				allAck = false
				break
			}
		}
		if allAck {
			return "Yep — I'm here.", true
		}
	}
	return "", false
}

func turnKey(text string) string {
	low := strings.ToLower(normalizeTranscript(text))
	var b strings.Builder
	for _, r := range low {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	turnDedupeMu     sync.Mutex
	recentPhoneTurns = map[string]time.Time{}
	recentLocalTurns = map[string]time.Time{}
)

func markTurn(dst map[string]time.Time, text string) {
	key := turnKey(text)
	if key == "" {
		return
	}
	now := time.Now()
	turnDedupeMu.Lock()
	for k, t := range dst {
		if now.Sub(t) > 30*time.Second {
			delete(dst, k)
		}
	}
	dst[key] = now
	turnDedupeMu.Unlock()
}

func turnRecent(src map[string]time.Time, text string, window time.Duration) bool {
	key := turnKey(text)
	if key == "" {
		return false
	}
	turnDedupeMu.Lock()
	defer turnDedupeMu.Unlock()
	t, ok := src[key]
	return ok && time.Since(t) < window
}

func markPhoneTurn(text string) { markTurn(recentPhoneTurns, text) }
func markLocalTurn(text string) { markTurn(recentLocalTurns, text) }
func phoneTurnRecent(text string, window time.Duration) bool {
	return turnRecent(recentPhoneTurns, text, window)
}
