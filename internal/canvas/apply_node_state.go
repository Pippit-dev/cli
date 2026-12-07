package canvas

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Pippit-dev/pippit-cli/internal/common"
)

// nodes holds the working state, including tombstones from this transaction.
// Embedded assets are decoded on demand so unrelated snapshot entries are ignored.
type applyNodeState struct {
	rootID   string
	nodes    map[string]map[string]json.RawMessage
	embedded map[string]json.RawMessage
}

// A snapshot can list a node before its document has been embedded.
func (s *applyNodeState) embeddedNode(id string) map[string]json.RawMessage {
	var node map[string]json.RawMessage
	if raw := s.embedded[id]; len(raw) == 0 || json.Unmarshal(raw, &node) != nil {
		return nil
	}
	if content := node["content"]; len(content) == 0 || content[0] != '{' {
		return nil
	}
	return node
}

func (s *applyNodeState) load(ctx context.Context, ids []string, runner *common.Runner) error {
	var missing []string
	for _, id := range ids {
		if _, loaded := s.nodes[id]; loaded {
			continue
		}
		node := s.embeddedNode(id)
		s.nodes[id] = node
		if node == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	result, err := queryAssets(ctx, missing, false, runner)
	if err != nil {
		return fmt.Errorf("canvas media identity preflight failed: %w", err)
	}
	for _, raw := range result.Assets {
		id, _ := assetIDFromRaw(raw)
		node, err := decodeNodeAsset(raw)
		if err != nil {
			return mediaIdentityError(id, "/content", err.Error())
		}
		if id == s.rootID && node["content"] == nil && node["assets"] != nil {
			if err := json.Unmarshal(node["assets"], &s.embedded); err != nil {
				return mediaIdentityError(id, "/assets", err.Error())
			}
			node = nil
			if err := json.Unmarshal(s.embedded[id], &node); err != nil {
				return mediaIdentityError(id, "/assets", "cannot read root asset in canvas snapshot")
			}
		}
		s.nodes[id] = node
	}
	return nil
}
