package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// Replay is an explicit per-channel opt-in. The v1 snapshots and legacy
// conversation_responses lack the routing/session provenance for this format.
const responsesReplayContextKey = "new-api.responses-local-replay"
const responsesReplayBilledKey = "new-api.responses-local-replay-billed"
const responsesReplayMaxBytes = 8 << 20
const responsesReplayTTL = 24 * time.Hour

func responsesReplayMaxDepth() int {
	return min(512, max(1, common.GetEnvOrDefault("RESPONSES_REPLAY_MAX_DEPTH", 512)))
}

type responsesReplayClientError string

func (e responsesReplayClientError) Error() string { return string(e) }

func IsResponsesReplayClientError(err error) bool {
	var invalid responsesReplayClientError
	return errors.Is(err, model.ErrResponsesReplayNotFound) || errors.As(err, &invalid)
}

type responsesReplayContext struct {
	chain    model.ResponsesReplayChain
	turn     model.ResponsesReplayTurn
	expanded json.RawMessage
	store    bool
}

// MarkResponsesReplayBilled pins the history used for token reservation. A
// first turn has no inherited history and may retry on a different channel.
func MarkResponsesReplayBilled(c *gin.Context, info *relaycommon.RelayInfo, request *dto.OpenAIResponsesRequest, enabled bool) {
	marker := [2]string{"", request.PreviousResponseID}
	if enabled {
		marker[0] = responsesReplayScope(info)
	}
	c.Set(responsesReplayBilledKey, marker)
}

func responsesReplayScope(info *relaycommon.RelayInfo) string {
	// Bind to the upstream account without persisting its key. Changing the
	// channel credential invalidates the old route even if its ID is reused.
	value := fmt.Sprintf("%d\x00%d\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s", info.ChannelId, info.ChannelType, info.ChannelCreateTime, info.ApiType, info.ChannelBaseUrl, info.ApiVersion, info.Organization, info.OriginModelName, info.UpstreamModelName)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value+"\x00"+common.GenerateHMAC("replay-account/v1\x00"+info.ApiKey))))
}

func replayMatches(chain *model.ResponsesReplayChain, info *relaycommon.RelayInfo, group, scope string) bool {
	return chain.UserID == info.UserId && chain.TokenID == info.TokenId &&
		chain.Route == scope && chain.GroupName == group &&
		(chain.ID == 0 || chain.ExpiresAt > time.Now().Unix())
}

func responsesReplayInput(raw json.RawMessage) ([]json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var text string
	if common.Unmarshal(raw, &text) == nil {
		message, err := common.Marshal(map[string]any{"type": "message", "role": "user", "content": text})
		return []json.RawMessage{message}, err
	}
	var items []json.RawMessage
	if err := common.Unmarshal(raw, &items); err != nil {
		return nil, responsesReplayClientError("local responses replay requires string or array input")
	}
	return items, nil
}

// responsesReplayStoredInput accepts only history-bearing item types. Tool
// declarations are current-turn-only; hosted-tool configuration must not enter history.
// Function arguments and tool outputs remain opaque application data.
func responsesReplayStoredInput(items []json.RawMessage) (json.RawMessage, error) {
	filtered := make([]json.RawMessage, 0, len(items))
	for _, raw := range items {
		var item map[string]json.RawMessage
		if err := common.Unmarshal(raw, &item); err != nil || item == nil {
			return nil, responsesReplayClientError("local responses replay requires object input items")
		}
		var kind string
		if len(item["type"]) > 0 {
			if err := common.Unmarshal(item["type"], &kind); err != nil {
				return nil, responsesReplayClientError("invalid local responses replay item type")
			}
		}
		switch strings.TrimSpace(kind) {
		case "additional_tools":
			continue
		case "", "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning":
		default:
			return nil, responsesReplayClientError("local responses replay does not support this history item type; put tool declarations in top-level tools")
		}
		for key := range item {
			switch strings.ToLower(key) {
			case "authorization", "headers", "api_key", "access_token", "credentials", "tools":
				return nil, responsesReplayClientError("local responses replay does not support credential or tool declaration fields on history items")
			}
		}
		filtered = append(filtered, raw)
	}
	return common.Marshal(filtered)
}

// PrepareResponsesReplay expands only canonical input and saved output before
// protocol conversion. It never imports instructions from a previous request.
func PrepareResponsesReplay(c *gin.Context, info *relaycommon.RelayInfo, request *dto.OpenAIResponsesRequest, enabled bool) (*dto.OpenAIResponsesRequest, error) {
	if !enabled {
		c.Set(responsesReplayContextKey, (*responsesReplayContext)(nil))
		return request, nil
	}
	if request == nil {
		return nil, responsesReplayClientError("responses request is required")
	}
	if info == nil || info.ChannelMeta == nil || info.UserId <= 0 || info.TokenId <= 0 {
		return nil, responsesReplayClientError("local responses replay requires an authenticated user and API token")
	}
	if info.ChannelIsMultiKey {
		return nil, responsesReplayClientError("local responses replay requires a single-key channel")
	}
	scope := responsesReplayScope(info)
	group := info.UsingGroup
	if auto := common.GetContextKeyString(c, constant.ContextKeyAutoGroup); auto != "" {
		group = auto
	}
	if value, exists := c.Get(responsesReplayBilledKey); exists {
		marker, ok := value.([2]string)
		if !ok || marker[1] != request.PreviousResponseID {
			return nil, model.ErrResponsesReplayNotFound
		}
		value, _ := c.Get(responsesReplayContextKey)
		cached, _ := value.(*responsesReplayContext)
		if marker[0] == scope && cached != nil && replayMatches(&cached.chain, info, group, scope) {
			cloned := *request
			cloned.Input = cached.expanded
			cloned.PreviousResponseID = ""
			return &cloned, nil
		}
		if request.PreviousResponseID != "" {
			return nil, model.ErrResponsesReplayNotFound
		}
		// Rebuild the first turn with the successful attempt's route and
		// group. No parent is read or added to the billed input.
	}
	c.Set(responsesReplayContextKey, (*responsesReplayContext)(nil))
	cloned := *request
	store := true
	if len(cloned.Store) != 0 && (bytes.Equal(bytes.TrimSpace(cloned.Store), []byte("null")) || common.Unmarshal(cloned.Store, &store) != nil) {
		return nil, responsesReplayClientError("store must be a boolean")
	}
	current, err := responsesReplayInput(cloned.Input)
	if err != nil {
		return nil, err
	}
	savedInput, err := responsesReplayStoredInput(current)
	if err != nil {
		return nil, err
	}
	turn := model.ResponsesReplayTurn{Depth: 1, Ancestors: "[]", Input: model.ReplayText(savedInput), PathBytes: len(savedInput)}
	s := currentRelaySession(c)
	chain := model.ResponsesReplayChain{UserID: info.UserId, TokenID: info.TokenId, Route: scope, ChannelID: info.ChannelId, GroupName: group, ModelName: info.OriginModelName}
	if s != nil {
		chain.SessionKey = s.key
	}
	if cloned.PreviousResponseID != "" {
		var previous *model.ResponsesReplayChain
		var parent *model.ResponsesReplayTurn
		if s != nil && s.chain != nil && s.previousID == cloned.PreviousResponseID {
			previous, parent = s.chain, s.parent
		} else {
			previous, parent, err = model.FindResponsesReplay(c.Request.Context(), cloned.PreviousResponseID, info.UserId, info.TokenId, time.Now().Unix())
			if errors.Is(err, model.ErrResponsesReplayNotFound) {
				return nil, err
			}
			if err != nil {
				return nil, errors.New("local responses replay storage could not be read")
			}
		}
		if !replayMatches(previous, info, group, scope) || (chain.SessionKey != "" && previous.SessionKey != chain.SessionKey) {
			return nil, model.ErrResponsesReplayNotFound
		}
		chain = *previous
		turn.Depth = parent.Depth + 1
		turn.ParentID = parent.ID
		turn.PathBytes += parent.PathBytes
		limit := responsesReplayMaxDepth()
		if turn.Depth > limit {
			return nil, responsesReplayClientError(fmt.Sprintf("local responses replay exceeds %d turns, compact history or start a new response", limit))
		}
		if turn.PathBytes > responsesReplayMaxBytes {
			return nil, responsesReplayClientError("local responses replay exceeds 8 MiB, compact history or start a new response")
		}
		history, path, err := model.LoadResponsesReplay(c.Request.Context(), parent, limit, responsesReplayMaxBytes)
		if err != nil {
			return nil, err
		}
		turn.Ancestors = path
		items := make([]json.RawMessage, 0, len(history)*2+len(current))
		for _, row := range history {
			for _, raw := range []model.ReplayText{row.Input, row.Output} {
				var parts []json.RawMessage
				if err := common.UnmarshalJsonStr(string(raw), &parts); err != nil {
					return nil, errors.New("local responses replay history is invalid")
				}
				items = append(items, parts...)
			}
		}
		current = append(items, current...)
		cloned.PreviousResponseID = ""
	}
	cloned.Input, err = common.Marshal(current)
	if err != nil {
		return nil, err
	}
	if turn.PathBytes > responsesReplayMaxBytes || len(cloned.Input) > responsesReplayMaxBytes {
		return nil, responsesReplayClientError("local responses replay exceeds 8 MiB, compact history or start a new response")
	}
	if chain.SessionKey == "" && store {
		chain.SessionKey = common.GenerateHMAC("replay-chain/v1\x00" + common.GetUUID())
		if s != nil {
			s.key = chain.SessionKey
			s.source = "local_chain"
			c.Set(relaySessionKey, s.key)
		}
	}
	c.Set(responsesReplayContextKey, &responsesReplayContext{chain: chain, turn: turn, expanded: cloned.Input, store: store})
	return &cloned, nil
}

// PersistResponsesReplay must run before delivering a success terminal. Failed,
// incomplete and cancelled responses never become usable previous response IDs.
func PersistResponsesReplay(c *gin.Context, info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse) error {
	value, _ := c.Get(responsesReplayContextKey)
	replay, _ := value.(*responsesReplayContext)
	if replay == nil {
		return nil
	}
	response.Store = false
	if !replay.store {
		return nil
	}
	if err := c.Request.Context().Err(); err != nil {
		return err
	}
	var status string
	if common.Unmarshal(response.Status, &status) != nil || status != "completed" {
		return nil
	}
	if response.ID == "" || len(response.ID) > 128 {
		return errors.New("invalid local responses replay response ID")
	}
	output, err := common.Marshal(response.Output)
	if err != nil {
		return err
	}
	var outputItems []json.RawMessage
	if err := common.Unmarshal(output, &outputItems); err != nil {
		return err
	}
	if output, err = responsesReplayStoredInput(outputItems); err != nil {
		return errors.New("local responses replay cannot store unsupported output credential fields")
	}
	if replay.turn.PathBytes+len(output) > responsesReplayMaxBytes {
		return errors.New("local responses replay exceeds 8 MiB")
	}
	if replay.chain.Route != responsesReplayScope(info) {
		return model.ErrResponsesReplayNotFound
	}
	chain, turn := replay.chain, replay.turn
	turn.Output = model.ReplayText(output)
	turn.PathBytes += len(output)
	turn.ResponseID = response.ID
	turn.CreatedAt = time.Now().Unix()
	chain.ExpiresAt = turn.CreatedAt + int64(responsesReplayTTL/time.Second)
	if err := model.InsertResponsesReplay(c.Request.Context(), &chain, &turn); err != nil {
		return errors.New("local responses replay storage could not be written")
	}
	response.Store = true
	return nil
}
