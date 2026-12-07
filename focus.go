package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// callMemberContent represents the content of a call.member (MSC3401) or m.rtc.member (MSC4143) state event.
type callMemberContent struct {
	Application   string       `json:"application"`
	CallID        string       `json:"call_id"`
	Scope         string       `json:"scope"`
	DeviceID      string       `json:"device_id"`
	Expires       int64        `json:"expires"`
	CreatedTS     int64        `json:"created_ts"`
	FocusActive   focusActive  `json:"focus_active"`
	FociPreferred []focusEntry `json:"foci_preferred"`
	RTCTransports []focusEntry `json:"rtc_transports"`
}

type focusActive struct {
	Type           string `json:"type"`
	FocusSelection string `json:"focus_selection"`
}

type focusEntry struct {
	Type              string `json:"type"`
	LiveKitAlias      string `json:"livekit_alias"`
	LiveKitServiceURL string `json:"livekit_service_url"`
}

// activeMembership is a parsed, non-expired call membership.
type activeMembership struct {
	Sender    string
	DeviceID  string
	CreatedTS int64
	Focus     []focusEntry
}

// TokenMeta carries additional metadata from token generation for debug/observability.
type TokenMeta struct {
	FocusSource   string // "local" or "breakout"
	ActiveMembers int
}

// RemoteSfuToken is a subscribe-only LiveKit connection credential for a federated
// member's remote SFU under multi_sfu.
type RemoteSfuToken struct {
	ServiceURL string `json:"service_url"`
	URL        string `json:"url"`
	JWT        string `json:"jwt"`
}

const maxRemoteSFUs = 5

var remoteSfuHTTP = &http.Client{Timeout: 4 * time.Second}

func normalizeServiceURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func isLiveKitFocusType(t string) bool {
	return t == "livekit" || t == "livekit_multi_sfu"
}

// extractLiveKitFoci returns LiveKit focus entries from either MSC4143 rtc_transports
// or MSC3401 foci_preferred.
func extractLiveKitFoci(content callMemberContent) []focusEntry {
	var out []focusEntry
	for _, f := range content.RTCTransports {
		if isLiveKitFocusType(f.Type) && strings.TrimSpace(f.LiveKitServiceURL) != "" {
			f.LiveKitServiceURL = normalizeServiceURL(f.LiveKitServiceURL)
			out = append(out, f)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, f := range content.FociPreferred {
		if isLiveKitFocusType(f.Type) && strings.TrimSpace(f.LiveKitServiceURL) != "" {
			f.LiveKitServiceURL = normalizeServiceURL(f.LiveKitServiceURL)
			out = append(out, f)
		}
	}
	return out
}

// collectCallMemberEvents merges both org.matrix.msc3401.call.member and m.rtc.member
// events from a room state map.
func collectCallMemberEvents(stateMap mautrix.RoomStateMap) map[string]*event.Event {
	merged := make(map[string]*event.Event)
	for sk, evt := range stateMap[callMemberEventType] {
		merged[sk] = evt
	}
	for sk, evt := range stateMap[rtcMemberEventType] {
		if _, exists := merged[sk]; !exists {
			merged[sk] = evt
		}
	}
	return merged
}

func isBlockedIP(ip net.IP) bool {
	return ip == nil ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

// validateRemoteSfuURL validates a federated lk-jwt-service URL before the bot sends
// its OpenID token to it (SSRF + scheme + credential/query injection guard).
func validateRemoteSfuURL(raw string) (string, error) {
	norm := normalizeServiceURL(raw)
	if norm == "" {
		return "", errors.New("empty SFU URL")
	}
	u, err := url.Parse(norm)
	if err != nil {
		return "", fmt.Errorf("invalid SFU URL: %w", err)
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("refusing non-HTTPS SFU URL scheme %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("SFU URL must not contain userinfo, query, or fragment")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return "", fmt.Errorf("refusing local SFU host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
		return "", fmt.Errorf("refusing private/loopback SFU IP %q", host)
	}
	return norm, nil
}

func validateReturnedLiveKitURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || trimmed == "" {
		return "", errors.New("invalid LiveKit URL")
	}
	if u.Scheme != "wss" && u.Scheme != "https" {
		return "", fmt.Errorf("refusing non-TLS LiveKit URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return "", fmt.Errorf("refusing local LiveKit host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
		return "", fmt.Errorf("refusing private/loopback LiveKit IP %q", host)
	}
	return u.String(), nil
}

// remoteServiceURLsFromMemberships extracts distinct non-local SFU service URLs
// advertised by active members.
func remoteServiceURLsFromMemberships(active []activeMembership, ownServiceURL string) []string {
	ownNorm := normalizeServiceURL(ownServiceURL)
	seen := make(map[string]struct{})
	var urls []string
	for _, m := range active {
		for _, f := range m.Focus {
			u := normalizeServiceURL(f.LiveKitServiceURL)
			if u == "" || u == ownNorm {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			urls = append(urls, u)
			if len(urls) >= maxRemoteSFUs {
				return urls
			}
		}
	}
	return urls
}

// GetGuestToken issues a guest's LiveKit JWT on the bot's OWN SFU.
//
// Multi-SFU (Element Call's default since v0.21; it dropped "oldest membership" in v0.25):
// every member publishes on its own homeserver's SFU. This used to follow the oldest member's
// focus and, when that was another server's, ask THAT lk-jwt-service — which gives users of
// other servers a subscribe-only token, so the guest couldn't be heard (audit 2026-11-08).
// The active-membership count is still read for RequireActiveCall.
func (svc *Service) GetGuestToken(
	ctx context.Context,
	matrixRoomID string,
	roomID id.RoomID,
	deviceID string,
	sessionID string,
	displayName string,
	ttlSeconds int,
) (jwt, livekitURL, lkRoom string, meta TokenMeta, err error) {
	if active, aerr := svc.getActiveCallMemberships(ctx, roomID); aerr == nil {
		meta.ActiveMembers = len(active)
	} else {
		logf("focus", "Could not count call memberships in %s: %v", roomID, aerr)
	}
	meta.FocusSource = "local"
	lkRoom = LiveKitRoomAliasForMode(matrixRoomID, svc.Config.LiveKitRoomAliasMode)
	lkIdent := LiveKitIdentity(svc.BotUserID, deviceID)
	jwt, err = MakeGuestJWT(
		svc.Config.LiveKitAPIKey,
		svc.Config.LiveKitAPISecret,
		lkRoom,
		lkIdent,
		displayName,
		ttlSeconds,
	)
	if err != nil {
		return "", "", "", meta, fmt.Errorf("create local JWT: %w", err)
	}
	return jwt, svc.Config.LiveKitURL, lkRoom, meta, nil
}

// FetchRemoteSfuTokens obtains subscribe-only LiveKit tokens from federated members'
// SFUs (multi_sfu) so standalone guests can also see/hear callers on remote homeservers.
// Best-effort: failures on a remote SFU are logged and skipped so joining the main call
// is never blocked.
func (svc *Service) FetchRemoteSfuTokens(
	ctx context.Context,
	matrixRoomID string,
	roomID id.RoomID,
	deviceID string,
) []RemoteSfuToken {
	active, err := svc.getActiveCallMemberships(ctx, roomID)
	if err != nil || len(active) == 0 {
		return nil
	}
	remoteURLs := remoteServiceURLsFromMemberships(active, svc.Config.LiveKitServiceURL)
	if len(remoteURLs) == 0 {
		return nil
	}

	openIDResp, err := svc.Client.RequestOpenIDToken(ctx)
	if err != nil {
		logf("focus", "Could not request OpenID token for remote SFUs in %s: %v", roomID, err)
		return nil
	}

	reqBody, err := json.Marshal(map[string]interface{}{
		"room":      matrixRoomID,
		"device_id": deviceID,
		"openid_token": map[string]interface{}{
			"access_token":       openIDResp.AccessToken,
			"token_type":         openIDResp.TokenType,
			"matrix_server_name": openIDResp.MatrixServerName,
			"expires_in":         openIDResp.ExpiresIn,
		},
	})
	if err != nil {
		return nil
	}

	var tokens []RemoteSfuToken
	for _, rawURL := range remoteURLs {
		safeURL, verr := validateRemoteSfuURL(rawURL)
		if verr != nil {
			logf("focus", "Skipping remote SFU %q: %v", rawURL, verr)
			continue
		}
		// Resolve host IPs to guard against DNS-rebinding to private/loopback ranges.
		if parsed, perr := url.Parse(safeURL); perr == nil {
			if ips, lerr := net.DefaultResolver.LookupIPAddr(ctx, parsed.Hostname()); lerr == nil {
				blocked := false
				for _, ipAddr := range ips {
					if isBlockedIP(ipAddr.IP) {
						blocked = true
						break
					}
				}
				if blocked {
					logf("focus", "Skipping remote SFU %q: resolves to private/loopback IP", safeURL)
					continue
				}
			}
		}

		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, safeURL+"/sfu/get", bytes.NewReader(reqBody))
		if rerr != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, derr := remoteSfuHTTP.Do(req)
		if derr != nil {
			logf("focus", "Remote SFU %s request failed: %v", safeURL, derr)
			continue
		}
		var data struct {
			JWT string `json:"jwt"`
			URL string `json:"url"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&data)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil || data.JWT == "" {
			logf("focus", "Remote SFU %s returned HTTP %d", safeURL, resp.StatusCode)
			continue
		}
		lkURL, lerr := validateReturnedLiveKitURL(data.URL)
		if lerr != nil {
			logf("focus", "Remote SFU %s returned invalid LiveKit URL: %v", safeURL, lerr)
			continue
		}
		tokens = append(tokens, RemoteSfuToken{
			ServiceURL: safeURL,
			URL:        lkURL,
			JWT:        data.JWT,
		})
	}
	return tokens
}

// getActiveCallMemberships fetches and filters call.member / m.rtc.member state events in a room.
func (svc *Service) getActiveCallMemberships(ctx context.Context, roomID id.RoomID) ([]activeMembership, error) {
	stateMap, err := svc.Client.State(ctx, roomID)
	if err != nil {
		return nil, fmt.Errorf("fetch room state: %w", err)
	}
	return parseActiveCallMemberships(collectCallMemberEvents(stateMap), time.Now().UnixMilli()), nil
}

func parseActiveCallMemberships(memberEvents map[string]*event.Event, nowMS int64) []activeMembership {
	var active []activeMembership
	for _, evt := range memberEvents {
		var content callMemberContent
		raw, _ := json.Marshal(evt.Content.Raw)
		if err := json.Unmarshal(raw, &content); err != nil {
			continue
		}
		foci := extractLiveKitFoci(content)
		if content.DeviceID == "" || len(foci) == 0 {
			continue
		}

		created := content.CreatedTS
		if created == 0 {
			created = evt.Timestamp
		}
		expires := content.Expires
		if expires == 0 {
			expires = 7200000
		}

		if nowMS-created < expires {
			active = append(active, activeMembership{
				Sender:    evt.Sender.String(),
				DeviceID:  content.DeviceID,
				CreatedTS: created,
				Focus:     foci,
			})
		}
	}
	return active
}

// ResolveActiveFocusTrace inspects active call memberships and reports multi_sfu focus
// details (own publish SFU + any federated remote SFUs) for debug endpoints.
func (svc *Service) ResolveActiveFocusTrace(ctx context.Context, roomID id.RoomID) (map[string]interface{}, error) {
	trace := map[string]interface{}{
		"focus_selection": "multi_sfu",
	}

	stateMap, err := svc.Client.State(ctx, roomID)
	if err != nil {
		trace["error"] = fmt.Sprintf("fetch room state: %v", err)
		return trace, err
	}

	memberEvents := collectCallMemberEvents(stateMap)
	trace["total_call_member_events"] = len(memberEvents)

	now := time.Now().UnixMilli()
	var active []activeMembership
	var memberDetails []map[string]interface{}

	for stateKey, evt := range memberEvents {
		var content callMemberContent
		raw, _ := json.Marshal(evt.Content.Raw)
		if err := json.Unmarshal(raw, &content); err != nil {
			memberDetails = append(memberDetails, map[string]interface{}{
				"state_key":   stateKey,
				"parse_error": err.Error(),
			})
			continue
		}

		foci := extractLiveKitFoci(content)
		created := content.CreatedTS
		if created == 0 {
			created = evt.Timestamp
		}
		expires := content.Expires
		if expires == 0 {
			expires = 7200000
		}

		ageMs := now - created
		isExpired := ageMs >= expires

		detail := map[string]interface{}{
			"state_key":       stateKey,
			"sender":          evt.Sender.String(),
			"device_id":       content.DeviceID,
			"focus_selection": content.FocusActive.FocusSelection,
			"created_ts":      created,
			"expires":         expires,
			"age_ms":          ageMs,
			"age_s":           ageMs / 1000,
			"is_expired":      isExpired,
			"is_empty":        content.DeviceID == "" || len(foci) == 0,
		}

		if len(foci) > 0 {
			var focusList []map[string]interface{}
			for _, f := range foci {
				focusList = append(focusList, map[string]interface{}{
					"type":                f.Type,
					"livekit_service_url": f.LiveKitServiceURL,
					"livekit_alias":       f.LiveKitAlias,
				})
			}
			detail["foci"] = focusList
		}

		memberDetails = append(memberDetails, detail)

		if !isExpired && content.DeviceID != "" && len(foci) > 0 {
			active = append(active, activeMembership{
				Sender:    evt.Sender.String(),
				DeviceID:  content.DeviceID,
				CreatedTS: created,
				Focus:     foci,
			})
		}
	}

	ownURL := normalizeServiceURL(svc.Config.LiveKitServiceURL)
	remoteSFUs := remoteServiceURLsFromMemberships(active, ownURL)

	trace["members"] = memberDetails
	trace["active_members_count"] = len(active)
	trace["own_service_url"] = ownURL
	trace["selected_service_url"] = ownURL
	trace["is_local"] = true
	trace["remote_sfus"] = remoteSFUs

	if len(remoteSFUs) > 0 {
		trace["resolution"] = fmt.Sprintf("multi_sfu: guests publish on own SFU (+ %d remote SFU(s) for subscribe)", len(remoteSFUs))
	} else {
		trace["resolution"] = "multi_sfu: guests publish on own SFU"
	}

	return trace, nil
}
