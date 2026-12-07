package canvas

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Pippit-dev/pippit-cli/internal/common"
)

const generationReferencesPath = "/content/generation/references"

func touchesGenerationReferences(path string) bool {
	switch strings.ToLower(path) {
	case "", "/type", "/content", "/content/generation", generationReferencesPath:
		return true
	}
	return strings.HasPrefix(strings.ToLower(path), generationReferencesPath+"/")
}

type audioEdgeReference struct {
	target, path, nodeAssetID, material, cloud string
}

func audioEdgeReferences(target string, node map[string]json.RawMessage) ([]audioEdgeReference, error) {
	var content struct {
		Generation struct {
			References []json.RawMessage
		}
	}
	raw, err := identityField(node, "content")
	if err != nil {
		return nil, mediaIdentityError(target, "/content", err.Error())
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, mediaIdentityError(target, generationReferencesPath, err.Error())
	}
	var result []audioEdgeReference
	for i, entry := range content.Generation.References {
		var tag struct{ Type, ReferenceSource string }
		if json.Unmarshal(entry, &tag) != nil || tag.Type != "audio" || tag.ReferenceSource != "canvas-edge" {
			continue
		}
		path := fmt.Sprintf("%s/%d", generationReferencesPath, i)
		var ref struct{ EdgeID, SourceNodeID, NodeAssetID, PippitAssetID, AssetID string }
		if err := json.Unmarshal(entry, &ref); err != nil {
			return nil, mediaIdentityError(target, path, "audio reference IDs must be JSON strings")
		}
		if ref.AssetID != "" && ref.AssetID == ref.PippitAssetID {
			return nil, mediaIdentityError(target, path+"/pippitAssetId", "use the source audio output's Pippit material ID; assetId holds the cloud media ID")
		}
		if strings.TrimSpace(ref.EdgeID) == "" || strings.TrimSpace(ref.NodeAssetID) == "" || strings.TrimSpace(ref.SourceNodeID) == "" {
			return nil, mediaIdentityError(target, path, "audio canvas-edge requires edgeId, sourceNodeId and nodeAssetId from the connected source")
		}
		if ref.AssetID == "" && ref.PippitAssetID == "" {
			continue // A connected node may still be waiting for its first output.
		}
		result = append(result, audioEdgeReference{target, path, ref.NodeAssetID, ref.PippitAssetID, ref.AssetID})
	}
	return result, nil
}

// Prefer the source node's final state in this transaction. Fetch remaining
// source nodes once even when several targets reference the same audio.
func validateAudioReferenceSources(ctx context.Context, refs []audioEdgeReference, nodes map[string]map[string]json.RawMessage, runner *common.Runner) error {
	var missing []string
	for _, ref := range refs {
		if _, known := nodes[ref.nodeAssetID]; !known {
			missing = append(missing, ref.nodeAssetID)
			nodes[ref.nodeAssetID] = nil
		}
	}
	if len(missing) > 0 {
		result, err := queryAssets(ctx, missing, false, runner)
		if err != nil {
			return fmt.Errorf("canvas audio reference preflight failed: %w", err)
		}
		for _, raw := range result.Assets {
			id, _ := assetIDFromRaw(raw)
			node, err := decodeNodeAsset(raw)
			if err != nil {
				return mediaIdentityError(id, "/content", err.Error())
			}
			nodes[id] = node
		}
	}
	for _, ref := range refs {
		kind, material, cloud, err := readNodeIdentity(nodes[ref.nodeAssetID])
		if err != nil || kind != "audio" {
			return mediaIdentityError(ref.target, ref.path+"/nodeAssetId", "expected a readable source audio node")
		}
		if ref.material == "" || ref.material != material {
			return mediaIdentityError(ref.target, ref.path+"/pippitAssetId", "use content.pippitAssetId of the source audio node")
		}
		if ref.cloud != "" && ref.cloud != cloud {
			return mediaIdentityError(ref.target, ref.path+"/assetId", "use content.assetId of the source audio node")
		}
	}
	return nil
}
