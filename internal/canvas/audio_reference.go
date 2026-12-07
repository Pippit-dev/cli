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
	target, path, edgeID, nodeAssetID, material, cloud string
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
		var tag struct{ Type string }
		if json.Unmarshal(entry, &tag) != nil || tag.Type != "audio" {
			continue
		}
		path := fmt.Sprintf("%s/%d", generationReferencesPath, i)
		var ref struct{ ReferenceSource, EdgeID, SourceNodeID, NodeAssetID, PippitAssetID, AssetID string }
		if err := json.Unmarshal(entry, &ref); err != nil {
			return nil, mediaIdentityError(target, path, "audio reference IDs must be JSON strings")
		}
		// The SDK also treats legacy drafts carrying either binding field as edge references.
		if ref.ReferenceSource != "canvas-edge" && ref.EdgeID == "" && ref.SourceNodeID == "" {
			continue
		}
		if ref.AssetID != "" && ref.AssetID == ref.PippitAssetID {
			return nil, mediaIdentityError(target, path+"/pippitAssetId", "use the source audio output's Pippit material ID; assetId holds the cloud media ID")
		}
		if strings.TrimSpace(ref.EdgeID) == "" || strings.TrimSpace(ref.NodeAssetID) == "" || strings.TrimSpace(ref.SourceNodeID) == "" {
			return nil, mediaIdentityError(target, path, "audio canvas-edge requires edgeId, sourceNodeId and nodeAssetId from the connected source")
		}
		if ref.NodeAssetID != ref.SourceNodeID {
			return nil, mediaIdentityError(target, path+"/nodeAssetId", "expected the audio node identified by sourceNodeId")
		}
		result = append(result, audioEdgeReference{target: target, path: path, edgeID: ref.EdgeID, nodeAssetID: ref.NodeAssetID, material: ref.PippitAssetID, cloud: ref.AssetID})
	}
	return result, nil
}

// Prefer the source node's final state in this transaction. Fetch remaining
// source nodes once even when several targets reference the same audio.
func validateAudioReferenceSources(ctx context.Context, request ApplyRequest, refs []audioEdgeReference, nodes map[string]map[string]json.RawMessage, runner *common.Runner) error {
	if len(refs) == 0 {
		return nil
	}
	rootID := request.RootPippitAssetID
	if rootID == "" {
		return mediaIdentityError(refs[0].target, refs[0].path+"/edgeId", "root_pippit_asset_id is required to verify the canvas edge")
	}
	var missing []string
	if _, known := nodes[rootID]; !known {
		missing = append(missing, rootID)
		nodes[rootID] = nil
	}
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
			node, err := decodeApplyAsset(raw, id, rootID)
			if err != nil {
				return mediaIdentityError(id, "/content", err.Error())
			}
			nodes[id] = node
		}
	}
	edges, err := finalAudioReferenceEdges(rootID, nodes[rootID], request.Transactions[0].Patches)
	if err != nil {
		return mediaIdentityError(rootID, "/content/edges", err.Error())
	}
	for _, ref := range refs {
		edge, ok := edges[ref.edgeID]
		if !ok || edge.ID != ref.edgeID || edge.Target != ref.target {
			return mediaIdentityError(ref.target, ref.path+"/edgeId", "expected an incoming canvas edge for this audio node")
		}
		if edge.Source != ref.nodeAssetID {
			return mediaIdentityError(ref.target, ref.path+"/sourceNodeId", "expected the source of the referenced canvas edge")
		}
		kind, material, cloud, err := readNodeIdentity(nodes[ref.nodeAssetID])
		if err != nil || kind != "audio" {
			return mediaIdentityError(ref.target, ref.path+"/nodeAssetId", "expected a readable source audio node")
		}
		if ref.material == "" && ref.cloud == "" {
			continue // A connected audio node may still be waiting for its first output.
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

// Snapshots may store the root directly or in the document's assets map.
func decodeApplyAsset(raw json.RawMessage, id, rootID string) (map[string]json.RawMessage, error) {
	node, err := decodeNodeAsset(raw)
	if err != nil || id != rootID || node["assets"] == nil || node["content"] != nil {
		return node, err
	}
	var assets map[string]json.RawMessage
	if err := json.Unmarshal(node["assets"], &assets); err != nil {
		return nil, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(assets[rootID], &root); err != nil {
		return nil, fmt.Errorf("cannot read root asset %q in canvas snapshot: %w", rootID, err)
	}
	return root, nil
}

type audioReferenceEdge struct {
	ID, Source, Target string
}

func finalAudioReferenceEdges(rootID string, root map[string]json.RawMessage, patches []PatchEntry) (map[string]audioReferenceEdge, error) {
	// The identity projection has already applied whole-root and content writes.
	// Only edge edits after the last such replacement survive in the final graph.
	remaining := patches
	for i := len(patches) - 1; i >= 0; i-- {
		if patches[i].AssetID == rootID && (patches[i].Path == "" || patches[i].Path == "/content") {
			remaining = patches[i+1:]
			break
		}
	}
	for _, patch := range remaining {
		if patch.AssetID != rootID || (patch.Path != "/content/edges" && !strings.HasPrefix(patch.Path, "/content/edges/")) {
			continue
		}
		var err error
		root, err = projectIdentityPatch(root, patch)
		if err != nil {
			return nil, err
		}
	}
	kind, err := identityString(root, "type")
	if err != nil || kind != "canvas" {
		return nil, fmt.Errorf("expected the canvas root asset")
	}
	var content struct{ Edges map[string]audioReferenceEdge }
	if err := json.Unmarshal(root["content"], &content); err != nil {
		return nil, fmt.Errorf("cannot read canvas edges: %w", err)
	}
	return content.Edges, nil
}
