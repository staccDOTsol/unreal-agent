package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestNormalizeAndOpenDomain(t *testing.T) {
	got := normalizeTranscript("OpenX.com on one of the computers.")
	if !strings.Contains(strings.ToLower(got), "open x.com") {
		t.Fatalf("normalize OpenX.com => %q", got)
	}
	if dom := extractOpenDomain("open x.com on one of the computers"); dom != "x.com" {
		t.Fatalf("extractOpenDomain open x.com => %q", dom)
	}
	if dom := extractOpenDomain("open a new tab and go to x.com"); dom != "x.com" {
		t.Fatalf("extractOpenDomain new tab => %q", dom)
	}
}

func TestTryFastSmalltalk(t *testing.T) {
	cases := map[string]string{
		"Hello?":          "Hey — I'm here.",
		"thanks":          "Anytime.",
		"yeah":            "Yep — I'm here.",
		"Bro I and um":    "I'm here — go ahead.",
		"how are you":     "Doing well — what do you need?",
		"hey skydive hi":  "Hey — I'm here.",
		"alright cool ok": "Yep — I'm here.",
	}
	for in, want := range cases {
		got, ok := tryFastSmalltalk(in)
		if !ok || got != want {
			t.Fatalf("tryFastSmalltalk(%q) = %q,%v want %q,true", in, got, ok, want)
		}
	}
	if _, ok := tryFastSmalltalk("open x.com"); ok {
		t.Fatal("open x.com must not be handled by smalltalk")
	}
	if _, ok := tryFastSmalltalk("what is on my screen"); ok {
		t.Fatal("screen query must not be handled by smalltalk")
	}
}

func TestTurnDedupe(t *testing.T) {
	markPhoneTurn("Open X dot com")
	if !phoneTurnRecent("open x.com", 5*time.Second) {
		t.Fatal("expected phone turn recent")
	}
	if phoneTurnRecent("something else", 5*time.Second) {
		t.Fatal("unexpected match")
	}
}

func TestExecCUCommandLocalAnnotationsSafe(t *testing.T) {
	res := execCUCommandLocal("test", map[string]any{"type": "computer.annotations.clear"})
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("annotation clear local failed: %#v", res)
	}
	res = execCUCommandLocal("test", map[string]any{"type": "computer.sleep", "ms": 10})
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("sleep local failed: %#v", res)
	}
	res = execCUCommandLocal("test", map[string]any{"type": "bogus.command"})
	if ok, _ := res["ok"].(bool); ok {
		t.Fatalf("bogus command should fail: %#v", res)
	}
}

func TestListenToggle(t *testing.T) {
	// Isolate marker writes to a temp home so tests never touch the live
	// ~/.unreal-agent/local_listen.off switch.
	oldHome := skyHome
	skyHome = t.TempDir()
	defer func() { skyHome = oldHome }()
	localListenEnabled.Store(true)
	if setLocalListen(false) {
		t.Fatal("setLocalListen(false) returned true")
	}
	if localListenEnabled.Load() {
		t.Fatal("local listen should be disabled")
	}
	if _, err := os.Stat(listenMarkerPath()); err != nil {
		t.Fatalf("marker missing: %v", err)
	}
	if !setLocalListen(true) || !localListenEnabled.Load() {
		t.Fatal("re-enable failed")
	}
	if _, err := os.Stat(listenMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("marker should be removed: %v", err)
	}
}

func TestPhoneNeedsTools(t *testing.T) {
	quick := []string{
		"What is 7+7?",
		"Okay, continue.",
		"What's on my screen right now?",
		"Until this works, I'll manage my ex, buddy.",
		"Summarize my open tabs.",
	}
	for _, q := range quick {
		if phoneNeedsTools(q) {
			t.Errorf("phoneNeedsTools(%q) = true, want false (quick path)", q)
		}
	}
	actions := []string{
		"Open x.com", "click on Notifications", "scroll down", "Email me the instructions",
		"look at my new pinned post", "read my notifications", "type hello", "close Brave",
		"Have the other Mac email it to me.",
	}
	for _, a := range actions {
		if !phoneNeedsTools(a) {
			t.Errorf("phoneNeedsTools(%q) = false, want true (tool loop)", a)
		}
	}
}

func TestPhoneRepairAndWorkflowIntents(t *testing.T) {
	repairs := []string{
		"Get Skydive functional on both Macs.",
		"fix Skyline on this Mac",
		"I need you to tell me what to run to get Skyline to work properly on this fucking Mac.",
		"check status of skydive and skyphone",
		"repair voice on both macs",
	}
	for _, r := range repairs {
		if !isRepairIntent(r) {
			t.Errorf("isRepairIntent(%q) = false, want true", r)
		}
	}
	if isRepairIntent("What's on my screen right now?") {
		t.Error("screen question should not be repair intent")
	}
	if isRepairIntent("Hold on, I'm just gonna fucking do this.") {
		t.Error("rant should not be repair intent")
	}
	workflows := []string{
		"Brian, take over all my fucking development workflow.",
		"take over my dev workflow",
		"handle this development workflow for me",
	}
	for _, w := range workflows {
		if !isWorkflowTakeoverIntent(w) {
			t.Errorf("isWorkflowTakeoverIntent(%q) = false, want true", w)
		}
	}
	if isWorkflowTakeoverIntent("what's the weather") {
		t.Error("weather should not be workflow takeover")
	}
	for _, a := range []string{
		"Get Skydive functional on both Macs.",
		"fix the build",
		"configure the app",
		"deploy the site",
		"install Xcode",
		"take over my development workflow",
	} {
		if !phoneNeedsTools(a) {
			t.Errorf("phoneNeedsTools(%q) = false, want true (action)", a)
		}
	}
	for _, q := range []string{"All right, fuck this shit, man.", "Hold on, I'm just gonna fucking do this.", "Okay, continue."} {
		if phoneNeedsTools(q) {
			t.Errorf("phoneNeedsTools(%q) = true, want false (quick)", q)
		}
	}
}
