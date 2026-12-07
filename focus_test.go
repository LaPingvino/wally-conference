package main

import (
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestBuildCallMemberContentUsesMultiSfu(t *testing.T) {
	now := int64(1700000000000)
	c := BuildCallMemberContent("GUEST_1234", "https://lk.example.com", "!room:example.com", 3600000, "Alice", now)
	fa, ok := c["focus_active"].(map[string]interface{})
	if !ok {
		t.Fatalf("focus_active missing or wrong type: %#v", c["focus_active"])
	}
	if fa["focus_selection"] != "multi_sfu" {
		t.Fatalf("expected focus_selection=multi_sfu, got %v", fa["focus_selection"])
	}
	if fa["type"] != "livekit" {
		t.Fatalf("expected type=livekit, got %v", fa["type"])
	}
	if c["created_ts"] != now {
		t.Fatalf("expected created_ts=%d, got %v", now, c["created_ts"])
	}
}

func TestExtractLiveKitFociSupportsMSC3401AndMSC4143(t *testing.T) {
	msc3401 := callMemberContent{
		FociPreferred: []focusEntry{
			{Type: "livekit", LiveKitServiceURL: "https://sfu1.example.com/", LiveKitAlias: "!r:example.com"},
		},
	}
	foci := extractLiveKitFoci(msc3401)
	if len(foci) != 1 || foci[0].LiveKitServiceURL != "https://sfu1.example.com" {
		t.Fatalf("MSC3401 foci not normalized: %#v", foci)
	}

	msc4143 := callMemberContent{
		RTCTransports: []focusEntry{
			{Type: "livekit_multi_sfu", LiveKitServiceURL: "https://sfu2.example.org///", LiveKitAlias: "!r:example.com"},
		},
		FociPreferred: []focusEntry{
			{Type: "livekit", LiveKitServiceURL: "https://fallback.example.org"},
		},
	}
	foci = extractLiveKitFoci(msc4143)
	if len(foci) != 1 || foci[0].LiveKitServiceURL != "https://sfu2.example.org" {
		t.Fatalf("MSC4143 rtc_transports should take precedence: %#v", foci)
	}
}

func TestCollectCallMemberEventsMergesMSC3401AndMRtcMember(t *testing.T) {
	now := time.Now().UnixMilli()
	stateMap := mautrix.RoomStateMap{
		callMemberEventType: {
			"_@alice:a.example_DEV1_m.call": {
				Sender:    id.UserID("@alice:a.example"),
				Timestamp: now,
				Content: event.Content{
					Raw: map[string]interface{}{
						"device_id":  "DEV1",
						"created_ts": now,
						"expires":    7200000,
						"foci_preferred": []interface{}{
							map[string]interface{}{
								"type":                "livekit",
								"livekit_service_url": "https://sfu.a.example/",
							},
						},
					},
				},
			},
		},
		rtcMemberEventType: {
			"_@bob:b.example_DEV2_m.call": {
				Sender:    id.UserID("@bob:b.example"),
				Timestamp: now,
				Content: event.Content{
					Raw: map[string]interface{}{
						"device_id":  "DEV2",
						"created_ts": now,
						"expires":    7200000,
						"rtc_transports": []interface{}{
							map[string]interface{}{
								"type":                "livekit_multi_sfu",
								"livekit_service_url": "https://sfu.b.example",
							},
						},
					},
				},
			},
		},
	}

	merged := collectCallMemberEvents(stateMap)
	active := parseActiveCallMemberships(merged, now)
	if len(active) != 2 {
		t.Fatalf("expected 2 active memberships across MSC3401 + m.rtc.member, got %d", len(active))
	}

	remotes := remoteServiceURLsFromMemberships(active, "https://sfu.a.example")
	if len(remotes) != 1 || remotes[0] != "https://sfu.b.example" {
		t.Fatalf("expected [https://sfu.b.example], got %#v", remotes)
	}
}

func TestValidateRemoteSfuURL(t *testing.T) {
	valid := []string{
		"https://livekit-jwt.example.com",
		"https://livekit-jwt.example.com/",
		"https://matrix.example.org/livekit/jwt",
	}
	for _, u := range valid {
		if _, err := validateRemoteSfuURL(u); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"http://livekit-jwt.example.com",
		"https://localhost/sfu",
		"https://127.0.0.1/sfu",
		"https://10.0.0.5/sfu",
		"https://192.168.1.1/sfu",
		"https://169.254.169.254/latest",
		"https://[::1]/sfu",
		"https://user:pass@livekit.example.com",
		"https://livekit.example.com?foo=bar",
		"https://livekit.example.com#frag",
		"javascript:alert(1)",
	}
	for _, u := range invalid {
		if _, err := validateRemoteSfuURL(u); err == nil {
			t.Errorf("expected %q to be rejected", u)
		}
	}
}

func TestMarshalJSStringEscapesScriptBreakout(t *testing.T) {
	out := marshalJSString(`!room:example.com</script><script>alert(1)</script>`)
	if strings.Contains(out, "</script>") || strings.Contains(out, "<script>") {
		t.Fatalf("unsafe script tag survived marshalJSString: %s", out)
	}
}
