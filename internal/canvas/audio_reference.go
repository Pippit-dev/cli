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
	target, path, edgeID, sourceNodeID, nodeAssetID, material, cloud string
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
		if ref.EdgeID == "" && strings.TrimSpace(ref.SourceNodeID) == "" {
			return nil, mediaIdentityError(target, path+"/edgeId", "expected edgeId or sourceNodeId for this audio node")
		}
		result = append(result, audioEdgeReference{
			target: target, path: path, edgeID: ref.EdgeID, sourceNodeID: ref.SourceNodeID,
			nodeAssetID: ref.NodeAssetID, material: ref.PippitAssetID, cloud: ref.AssetID,
		})
	}
	return result, nil
}

// Prefer the source node's final state in this transaction. Fetch remaining
// source nodes once even when several targets reference the same audio.
func validateAudioReferenceSources(ctx context.Context, request ApplyRequest, refs []audioEdgeReference, state *applyNodeState, runner *common.Runner) error {
	if len(refs) == 0 {
		return nil
	}
	rootID := request.RootPippitAssetID
	if rootID == "" {
		return mediaIdentityError(refs[0].target, refs[0].path+"/edgeId", "root_pippit_asset_id is required to verify the canvas edge")
	}
	if err := state.load(ctx, []string{rootID}, runner); err != nil {
		return err
	}
	edges, err := finalAudioReferenceEdges(rootID, state.nodes[rootID], request.Transactions[0].Patches)
	if err != nil {
		return mediaIdentityError(rootID, "/content/edges", err.Error())
	}
	var sources []string
	for _, ref := range refs {
		edge, err := resolveAudioReferenceEdge(edges, ref)
		if err != nil {
			return err
		}
		if ref.sourceNodeID != "" && edge.Source != ref.sourceNodeID {
			return mediaIdentityError(ref.target, ref.path+"/sourceNodeId", "expected the source of the referenced canvas edge")
		}
		if ref.nodeAssetID != "" && edge.Source != ref.nodeAssetID {
			return mediaIdentityError(ref.target, ref.path+"/nodeAssetId", "expected the source of the referenced canvas edge")
		}
		sources = append(sources, edge.Source)
	}
	if err := state.load(ctx, sources, runner); err != nil {
		return err
	}
	for i, ref := range refs {
		kind, material, cloud, err := readNodeIdentity(state.nodes[sources[i]])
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

type audioReferenceEdge struct {
	ID, Source, Target string
}

func resolveAudioReferenceEdge(edges map[string]audioReferenceEdge, ref audioEdgeReference) (audioReferenceEdge, error) {
	if ref.edgeID != "" {
		edge := edges[ref.edgeID]
		if edge.ID != ref.edgeID || edge.Target != ref.target || edge.Source == "" {
			return audioReferenceEdge{}, mediaIdentityError(ref.target, ref.path+"/edgeId", "expected an incoming canvas edge for this audio node")
		}
		return edge, nil
	}

	var match audioReferenceEdge
	for id, edge := range edges {
		if edge.Source != ref.sourceNodeID || edge.Target != ref.target {
			continue
		}
		if match.ID != "" || id == "" || edge.ID != id {
			return audioReferenceEdge{}, mediaIdentityError(ref.target, ref.path+"/edgeId", "provide an explicit edgeId to identify the incoming canvas edge")
		}
		match = edge
	}
	if match.ID == "" {
		return audioReferenceEdge{}, mediaIdentityError(ref.target, ref.path+"/sourceNodeId", "no incoming canvas edge from this source")
	}
	return match, nil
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
