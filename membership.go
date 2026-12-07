package main

import (
	"context"
	"fmt"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// callMemberEventType is the Matrix event type for call membership (MSC3401/MSC4143).
var callMemberEventType = event.Type{Type: "org.matrix.msc3401.call.member", Class: event.StateEventType}

// rtcMemberEventType is the MSC4143 MatrixRTC membership state event type.
var rtcMemberEventType = event.Type{Type: "m.rtc.member", Class: event.StateEventType}

// BuildCallMemberContent constructs a call.member state event payload for a guest.
// Uses focus_selection "multi_sfu" to match Element Call v0.25+ and Wally.
func BuildCallMemberContent(
	deviceID string,
	lkServiceURL string,
	lkAlias string,
	expiresMS int,
	displayName string,
	nowMS int64,
) map[string]interface{} {
	return map[string]interface{}{
		"application":  "m.call",
		"call_id":      "",
		"scope":        "m.room",
		"device_id":    deviceID,
		"expires":      expiresMS,
		"created_ts":   nowMS,
		"display_name": displayName,
		"focus_active": map[string]interface{}{
			"type":            "livekit",
			"focus_selection": "multi_sfu",
		},
		"foci_preferred": []map[string]interface{}{
			{
				"type":                "livekit",
				"livekit_alias":       lkAlias,
				"livekit_service_url": lkServiceURL,
			},
		},
	}
}

// SendCallMember sends a call.member state event into a Matrix room.
//
// The bot sends these events as itself, using a per-guest state key
// (_@bot:server_GUEST_xxx) so that Element Call sees each guest as a
// distinct call participant.
func SendCallMember(
	ctx context.Context,
	client *mautrix.Client,
	roomID id.RoomID,
	stateKey string,
	deviceID string,
	sessionID string,
	lkServiceURL string,
	lkAlias string,
	expiresMS int,
	displayName string,
) error {
	content := BuildCallMemberContent(deviceID, lkServiceURL, lkAlias, expiresMS, displayName, time.Now().UnixMilli())

	_, err := client.SendStateEvent(ctx, roomID, callMemberEventType, stateKey, content)
	if err != nil {
		return fmt.Errorf("send call.member: %w", err)
	}
	return nil
}

// ClearCallMember clears a call.member state event (empty content signals departure).
func ClearCallMember(
	ctx context.Context,
	client *mautrix.Client,
	roomID id.RoomID,
	stateKey string,
) error {
	_, err := client.SendStateEvent(ctx, roomID, callMemberEventType, stateKey, map[string]interface{}{})
	if err != nil {
		return fmt.Errorf("clear call.member: %w", err)
	}
	return nil
}
