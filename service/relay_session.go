package service

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"
)

const (
	relaySessionContext = "new-api.relay-session"
	relaySessionKey     = "new-api.relay-session-key"
	localResponsePrefix = "resp_local_"
)

type relaySession struct {
	client, source, raw, key string
	previousID               string
	chain                    *model.ResponsesReplayChain
	parent                   *model.ResponsesReplayTurn
}

func currentRelaySession(c *gin.Context) *relaySession {
	if c == nil {
		return nil
	}
	v, _ := c.Get(relaySessionContext)
	s, _ := v.(*relaySession)
	return s
}

func sessionHeaderNames() []string {
	names := []string{"x-opencode-session", "x-claude-code-session-id", "session-id", "session_id", "thread-id", "thread_id"}
	for alias := range strings.SplitSeq(common.GetEnvOrDefaultString("RELAY_SESSION_HEADERS", ""), ",") {
		name := strings.ToLower(strings.TrimSpace(alias))
		if name == "" || !httpguts.ValidHeaderFieldName(name) || slices.Contains(names, name) {
			continue
		}
		// Only conversation identifiers may be configured as aliases. Never treat
		// authentication or per-request tracing fields as sessions.
		if !strings.Contains(name, "session") && !strings.Contains(name, "conversation") && !strings.Contains(name, "thread") {
			continue
		}
		if slices.ContainsFunc([]string{"auth", "cookie", "token", "key", "secret", "credential", "request", "trace", "password"}, func(s string) bool { return strings.Contains(name, s) }) {
			continue
		}
		names = append(names, name)
	}
	return append(names, "x-session-id", "x-conversation-id")
}

func IsRelaySessionHeader(name string) bool {
	return slices.Contains(sessionHeaderNames(), strings.ToLower(strings.TrimSpace(name)))
}

// RelaySessionHeaderValue validates a raw pass_headers value against every
// incoming instance of this header before it can be forwarded.
func RelaySessionHeaderValue(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) == 0 || !validSessionID(values[0]) || slices.ContainsFunc(values, func(v string) bool { return v != values[0] }) {
		return ""
	}
	return values[0]
}

func relayClient(h http.Header) string {
	ua := strings.ToLower(h.Get("User-Agent"))
	switch {
	case h.Get("X-OpenCode-Client") != "" || h.Get("X-OpenCode-Session") != "":
		return "opencode"
	case h.Get("X-Claude-Code-Session-Id") != "":
		return "claude-code"
	case strings.Contains(strings.ToLower(h.Get("Originator")), "codex"):
		return "codex"
	case strings.Contains(ua, "opencode"):
		return "opencode"
	case strings.Contains(ua, "claude-code") || strings.Contains(ua, "claude-cli"):
		return "claude-code"
	case strings.Contains(ua, "codex"):
		return "codex"
	}
	return "unknown"
}

func validSessionID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for _, ch := range id {
		if ch < 0x21 || ch > 0x7e || ch == ',' {
			return false
		}
	}
	return true
}

func sessionFromHeaders(h http.Header) (string, string) {
	for _, name := range sessionHeaderNames() {
		if value := RelaySessionHeaderValue(h, name); value != "" {
			return strings.ReplaceAll(name, "_", "-"), value
		}
	}
	return "", ""
}

func claudeSession(value string) string {
	if strings.HasPrefix(value, "{") {
		var identity struct {
			SessionID string `json:"session_id"`
		}
		if common.UnmarshalJsonStr(value, &identity) == nil {
			return identity.SessionID
		}
	} else if strings.HasPrefix(value, "user_") {
		// Only the suffix after the account may identify the conversation.
		_, account, _ := strings.Cut(value, "_account_")
		_, id, _ := strings.Cut(account, "_session_")
		return id
	}
	return ""
}

// Read only the fields used by this protocol. In particular, a Responses
// header does not supersede the separate ownership check for a local parent.
func (s *relaySession) readBody(c *gin.Context, path string) error {
	cacheKey := common.GetEnvOrDefaultBool("RELAY_SESSION_PROMPT_CACHE_KEY", false)
	var paths []string
	switch path {
	case "/v1/responses":
		paths = []string{"previous_response_id"}
		if s.raw == "" {
			paths = append(paths, "conversation", "conversation.id")
		}
	case "/v1/messages":
		if s.raw != "" {
			return nil
		}
		paths = []string{"metadata.user_id"}
	case "/v1/chat/completions":
		if s.raw != "" || !cacheKey {
			return nil
		}
	default:
		return nil
	}
	if cacheKey && s.raw == "" {
		paths = append(paths, "prompt_cache_key")
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	fields, err := common.ReadBodyJSONFields(storage, paths...)
	if err != nil {
		return err
	}
	for i, field := range fields {
		if field.Type != ojson.String {
			continue
		}
		source, id := paths[i], field.String()
		switch source {
		case "previous_response_id":
			s.previousID = id
			continue
		case "conversation.id":
			source = "conversation"
		case "metadata.user_id":
			source, id = "x-claude-code-session-id", claudeSession(id)
		}
		if validSessionID(id) {
			s.source, s.raw = source, id
			break
		}
	}
	return nil
}

// IdentifyRelaySession runs after authentication, before any plugin or channel
// selection. WebSocket events may only use the original handshake headers.
func IdentifyRelaySession(c *gin.Context, handshake bool) error {
	path := c.Request.URL.Path
	if !handshake {
		if c.Request.Method != http.MethodPost {
			return nil
		}
		switch path {
		case "/v1/responses", "/v1/responses/compact", "/v1/chat/completions", "/v1/messages":
		default:
			gemini := strings.HasPrefix(path, "/v1/models/") || strings.HasPrefix(path, "/v1beta/models/")
			generate := strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent")
			if !gemini || !generate {
				return nil
			}
		}
	}
	s := &relaySession{client: relayClient(c.Request.Header)}
	s.source, s.raw = sessionFromHeaders(c.Request.Header)
	if !handshake {
		if err := s.readBody(c, path); err != nil {
			return err
		}
	}
	user, token := common.GetContextKeyInt(c, constant.ContextKeyUserId), common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	if s.raw != "" && user > 0 && token > 0 {
		s.key = common.GenerateHMACWithKey([]byte(common.CryptoSecret), fmt.Sprintf("relay-session/v1\x00%d\x00%d\x00%s\x00%s", user, token, s.source, s.raw))
	}
	if strings.HasPrefix(s.previousID, localResponsePrefix) {
		if len(s.previousID) > 128 {
			return model.ErrResponsesReplayNotFound
		}
		chain, parent, err := model.FindResponsesReplay(c.Request.Context(), s.previousID, user, token, time.Now().Unix())
		if err != nil {
			return err
		}
		if s.key != "" && s.key != chain.SessionKey {
			return model.ErrResponsesReplayNotFound
		}
		if s.key == "" {
			s.source = "previous_response_id"
		}
		s.key, s.chain, s.parent = chain.SessionKey, chain, parent
	}
	c.Set(relaySessionContext, s)
	if s.key != "" {
		c.Set(relaySessionKey, s.key)
	}
	return nil
}

// RelaySessionID never synthesizes a client ID. Managed IDs use a separate
// derivation domain and the selected channel, including on retries.
func RelaySessionID(c *gin.Context, channelID int, managed bool) string {
	s := currentRelaySession(c)
	if s == nil {
		return ""
	}
	if !managed {
		return s.raw
	}
	if s.key == "" || channelID <= 0 {
		return ""
	}
	if s.source == "local_chain" {
		// A temporary first-turn key belongs only to the replay attempt.
		// A retry to a native upstream must still enforce missing-ID policy.
		value, _ := c.Get(responsesReplayContextKey)
		replay, _ := value.(*responsesReplayContext)
		if replay == nil || replay.chain.ChannelID != channelID {
			return ""
		}
	}
	hash := common.GenerateHMACWithKey([]byte(common.CryptoSecret), fmt.Sprintf("relay-upstream/v1\x00%d\x00%s", channelID, s.key))
	var id uuid.UUID
	_, _ = hex.Decode(id[:], []byte(hash[:32]))
	id[6] = (id[6] & 0x0f) | 0x80
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

func NewLocalResponseID() string { return localResponsePrefix + common.GetUUID() }

// ValidateReplayReference also catches ingress plugins adding, replacing or
// dropping a local reference after the first route was selected.
func ValidateReplayReference(c *gin.Context, id string, enabled bool) error {
	s := currentRelaySession(c)
	if s != nil && s.chain != nil {
		if !enabled || id != s.previousID {
			return model.ErrResponsesReplayNotFound
		}
	} else if strings.HasPrefix(id, localResponsePrefix) {
		return model.ErrResponsesReplayNotFound
	}
	return nil
}

// A replay reference constrains every attempt without using the administrator
// pin path, which deliberately bypasses ordinary model and group checks.
func selectReplayChannel(c *gin.Context, chain *model.ResponsesReplayChain, modelName, group string) (*model.Channel, string, *ChannelSelectError) {
	denied := &ChannelSelectError{StatusCode: http.StatusBadRequest, Message: model.ErrResponsesReplayNotFound.Error()}
	constraints := GetChannelConstraints(c)
	if modelName != chain.ModelName || chain.ChannelID <= 0 || chain.ExpiresAt <= time.Now().Unix() {
		return nil, "", denied
	}
	if pin, ok, _ := constraints.ResolvedPin(); ok && pin.ChannelId != chain.ChannelID {
		return nil, "", denied
	}
	if group == "auto" {
		if !slices.Contains(GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup)), chain.GroupName) {
			return nil, "", denied
		}
	} else if group != chain.GroupName {
		return nil, "", denied
	}
	channel, err := model.CacheGetChannel(chain.ChannelID)
	if err != nil || channel == nil || channel.Status != common.ChannelStatusEnabled || channel.ChannelInfo.IsMultiKey || !channel.GetSetting().ResponsesLocalReplay {
		return nil, "", denied
	}
	if ok, _ := model.ChannelSatisfiesFilters(channel, modelName, constraints.Filters); !ok || !model.IsChannelEnabledForGroupModel(chain.GroupName, modelName, chain.ChannelID) {
		return nil, "", denied
	}
	if group == "auto" {
		common.SetContextKey(c, constant.ContextKeyAutoGroup, chain.GroupName)
	}
	// Retain matching header templates. The persisted route wins over cache.
	GetPreferredChannelByAffinity(c, modelName, group)
	return channel, chain.GroupName, nil
}
func IsRelaySessionRequest(c *gin.Context) bool { return currentRelaySession(c) != nil }
