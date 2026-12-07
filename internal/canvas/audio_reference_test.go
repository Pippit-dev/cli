package canvas

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestApplyAudioEdgeReference(t *testing.T) {
	const source = "source-node"
	const rootID = "root-canvas"
	const edges = `{"edge":{"id":"edge","source":"source-node","target":"` + testNodeID + `"},"second-edge":{"id":"second-edge","source":"source-node","target":"second-target"}}`
	const rootContent = `{"edges":` + edges + `}`
	const root = `{"type":"canvas","content":` + rootContent + `}`
	const reference = `{"type":"audio","referenceSource":"canvas-edge","edgeId":"edge","nodeAssetId":"source-node","sourceNodeId":"source-node","pippitAssetId":"audio-material","assetId":"cloud-audio"}`
	const generation = `{"model":"SeedAudio 1.5","prompt":"keep","references":[` + reference + `]}`
	const node = `{"type":"biz/audio","content":{"generation":` + generation + `}}`
	const refPath = generationReferencesPath + "/0"
	patch := func(path, value string) PatchEntry {
		return PatchEntry{AssetID: testNodeID, Op: "replace", Path: path, Value: json.RawMessage(value)}
	}
	incident := strings.ReplaceAll(generation, "audio-material", "cloud-audio")
	incident = strings.ReplaceAll(incident, `"nodeAssetId":"source-node","sourceNodeId":"source-node",`, "")
	valid := patch("/content/generation", generation)
	second := valid
	second.AssetID = "second-target"
	second.Value = json.RawMessage(strings.Replace(generation, `"edgeId":"edge"`, `"edgeId":"second-edge"`, 1))
	rootPatch := func(op, path, value string) PatchEntry {
		return PatchEntry{AssetID: rootID, Op: op, Path: path, Value: json.RawMessage(value)}
	}
	legacy := strings.Replace(generation, `"referenceSource":"canvas-edge",`, "", 1)
	edgeOnly := strings.Replace(legacy, `"nodeAssetId":"source-node","sourceNodeId":"source-node",`, "", 1)
	sourceOnly := strings.Replace(legacy, `"edgeId":"edge","nodeAssetId":"source-node",`, "", 1)
	sourcePatch := patch("/content/generation", sourceOnly)
	parallelEdge := rootPatch("add", "/content/edges/parallel", `{"id":"parallel","source":"source-node","target":"`+testNodeID+`"}`)
	embeddedOnly := strings.ReplaceAll(edgeOnly, "audio-material", "embedded-material")
	otherSource := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(generation, "source-node", "node-b"), "audio-material", "material-b"), "cloud-audio", "cloud-b")
	rewire := rootPatch("replace", "/content/edges/edge/source", `"node-b"`)

	for _, tc := range []struct {
		name            string
		base            string
		patches         []PatchEntry
		wantError       string
		wantSourceReads int
	}{
		{"incident", node, []PatchEntry{patch("/content/generation", incident)}, "pippitAssetId", 0},
		{"legacy-edge-only", node, []PatchEntry{patch("/content/generation", edgeOnly)}, "", 1},
		{"source-only-unique", node, []PatchEntry{sourcePatch}, "", 1},
		{"source-only-ambiguous", node, []PatchEntry{sourcePatch, parallelEdge}, "edgeId", 0},
		{"explicit-edge-among-parallel", node, []PatchEntry{valid, parallelEdge}, "", 1},
		{"source-only-deleted-edge", node, []PatchEntry{sourcePatch, rootPatch("remove", "/content/edges/edge", "")}, "sourceNodeId", 0},
		{"source-only-wrong-node-asset", node, []PatchEntry{patch("/content/generation", strings.Replace(legacy, `"edgeId":"edge","nodeAssetId":"source-node"`, `"nodeAssetId":"node-b"`, 1))}, "nodeAssetId", 0},
		{"placeholder-shared-source", node, []PatchEntry{sourcePatch, second}, "", 1},
		{"placeholder-wrong-material", node, []PatchEntry{patch("/content/generation", embeddedOnly)}, "pippitAssetId", 1},
		{"placeholder-source-missing", node, []PatchEntry{sourcePatch}, "nodeAssetId", 1},
		{"placeholder-null-content", node, []PatchEntry{sourcePatch}, "", 1},
		{"embedded-empty-content", node, []PatchEntry{sourcePatch}, "pippitAssetId", 0},
		{"edge-only-material-mismatch", node, []PatchEntry{patch("/content/generation", embeddedOnly)}, "pippitAssetId", 1},
		{"embedded-good", node, []PatchEntry{patch("/content/generation", embeddedOnly)}, "", 0},
		{"embedded-stale-material", node, []PatchEntry{valid}, "pippitAssetId", 0},
		{"embedded-deleted-in-transaction", node, []PatchEntry{valid, {AssetID: source, Op: "remove", Path: ""}}, "nodeAssetId", 0},
		{"embedded-source-updated", node, []PatchEntry{valid, {AssetID: source, Op: "replace", Path: "/content/pippitAssetId", Value: json.RawMessage(`"audio-material"`)}}, "", 0},
		{"legacy-valid", node, []PatchEntry{patch("/content/generation", legacy)}, "", 1},
		{"legacy-edge-cloud-id", node, []PatchEntry{patch("/content/generation", strings.ReplaceAll(legacy, "audio-material", "cloud-audio"))}, "pippitAssetId", 0},
		{"legacy-source-only-cloud-id", node, []PatchEntry{patch("/content/generation", strings.ReplaceAll(strings.ReplaceAll(legacy, `"edgeId":"edge",`, ""), "audio-material", "cloud-audio"))}, "pippitAssetId", 0},
		{"edge-to-A-output-from-B", node, []PatchEntry{patch("/content/generation", otherSource)}, "sourceNodeId", 0},
		{"other-target-edge", node, []PatchEntry{patch(refPath+"/edgeId", `"second-edge"`)}, "edgeId", 0},
		{"missing-edge", node, []PatchEntry{patch(refPath+"/edgeId", `"removed"`)}, "edgeId", 0},
		{"deleted-edge-in-batch", node, []PatchEntry{valid, rootPatch("remove", "/content/edges/edge", "")}, "edgeId", 0},
		{"rewire-in-batch", node, []PatchEntry{patch("/content/generation", otherSource), rewire}, "", 0},
		{"stale-after-rewire", node, []PatchEntry{rewire, valid}, "sourceNodeId", 0},
		{"rewire-overwritten-by-root-content", node, []PatchEntry{rewire, rootPatch("replace", "/content", rootContent), valid}, "", 1},
		{"created-root-then-rewire", node, []PatchEntry{rootPatch("add", "", root), rewire, patch("/content/generation", otherSource)}, "", 0},
		{"invalid-second-target", node, []PatchEntry{second, patch("/content/generation", incident)}, "pippitAssetId", 0},
		{"missing-source-node", node, []PatchEntry{{AssetID: testNodeID, Op: "remove", Path: refPath + "/sourceNodeId"}}, "", 1},
		{"missing-node-asset", node, []PatchEntry{{AssetID: testNodeID, Op: "remove", Path: refPath + "/nodeAssetId"}}, "", 1},
		{"wrong-material", node, []PatchEntry{patch(refPath+"/pippitAssetId", `"another-material"`)}, "pippitAssetId", 1},
		{"wrong-cloud", node, []PatchEntry{patch(refPath+"/assetId", `"another-cloud"`)}, "assetId", 1},
		{"missing-source", node, []PatchEntry{patch(refPath+"/nodeAssetId", `"unknown"`)}, "nodeAssetId", 0},
		{"repair-existing", strings.Replace(node, generation, incident, 1), []PatchEntry{valid}, "", 1},
		{"repair-in-transaction", node, []PatchEntry{patch(refPath+"/pippitAssetId", `"cloud-audio"`), patch(refPath+"/pippitAssetId", `"audio-material"`)}, "", 1},
		{"shared-source", node, []PatchEntry{valid, second}, "", 1},
		{"clear", node, []PatchEntry{{AssetID: testNodeID, Op: "remove", Path: refPath}}, "", 0},
		{"unrelated-prompt", strings.Replace(node, generation, incident, 1), []PatchEntry{patch("/content/generation/prompt", `"new"`)}, "", 0},
		{"upload", node, []PatchEntry{patch("/content/generation", strings.ReplaceAll(strings.Replace(incident, "canvas-edge", "upload", 1), `"edgeId":"edge",`, ""))}, "", 0},
		{"root-replace", node, []PatchEntry{patch("", strings.Replace(node, generation, incident, 1))}, "pippitAssetId", 0},
		{"source-created-in-batch", node, []PatchEntry{valid, {AssetID: source, Op: "add", Path: "", Value: json.RawMessage(`{"type":"biz/audio","content":{"pippitAssetId":"audio-material","assetId":"cloud-audio"}}`)}}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, _ := applyIdentityFixture(tc.patches, "")
			opts.Request.RootPippitAssetID = rootID
			writes, sourceReads := 0, 0
			client := &fakeClient{send: func(_ context.Context, path string, body, out any) error {
				switch path {
				case QueryPath:
					var assets []json.RawMessage
					for _, id := range body.(queryRequest).PippitAssetIDs {
						var asset any
						switch id {
						case rootID:
							embedded := ""
							if strings.HasPrefix(tc.name, "embedded-") {
								embedded = `,"source-node":{"type":"biz/audio","content":{"pippitAssetId":"embedded-material","assetId":"cloud-audio"}}`
							}
							if strings.HasPrefix(tc.name, "placeholder-") {
								embedded = `,"source-node":{"type":"biz/audio"}`
							}
							if tc.name == "placeholder-null-content" {
								embedded = `,"source-node":{"type":"biz/audio","content":null}`
							}
							if tc.name == "embedded-empty-content" {
								embedded = `,"source-node":{"type":"biz/audio","content":{}}`
							}
							snapshot := `{"root_canvas_id":"root-canvas","assets":{"root-canvas":` + root + embedded + `}}`
							asset = map[string]any{"PippitAssetID": id, "TextInfo": map[string]string{"content": snapshot}}
						case "node-b":
							asset = map[string]any{"PippitAssetID": id, "TextInfo": map[string]string{"content": `{"type":"biz/audio","content":{"pippitAssetId":"material-b","assetId":"cloud-b"}}`}}
						case testNodeID, "second-target":
							asset = map[string]any{"PippitAssetID": id, "TextInfo": map[string]string{"content": tc.base}}
						case source:
							sourceReads++
							if tc.name == "placeholder-source-missing" {
								continue
							}
							asset = map[string]any{"PippitAssetID": id, "TextInfo": map[string]string{"content": `{"type":"biz/audio","content":{"pippitAssetId":"audio-material","assetId":"cloud-audio"}}`}}
						case "audio-material":
							asset = map[string]any{"PippitAssetID": id, "AssetType": 3, "Audio": map[string]string{"asset_id": "cloud-audio"}}
						default:
							continue
						}
						raw, err := json.Marshal(asset)
						if err != nil {
							return err
						}
						assets = append(assets, raw)
					}
					payload, _ := json.Marshal(map[string]any{"ret": "0", "data": map[string]any{"Assets": assets}})
					return decodeInto(out, string(payload))
				case ApplyPath:
					writes++
					if !reflect.DeepEqual(body.(ApplyRequest).Transactions[0].Patches, tc.patches) {
						t.Fatal("unexpected modification to outgoing patches")
					}
					return decodeInto(out, fmt.Sprintf(`{"ret":"0","data":{"results":[{"transaction_id":"tx","status":"ack","asset_versions":{"%s":6,"second-target":6,"source-node":1,"root-canvas":3}}]}}`, testNodeID))
				default:
					return fmt.Errorf("unexpected endpoint %s", path)
				}
			}}
			_, err := Apply(context.Background(), opts, runnerWithClient(client))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), refPath) || !strings.Contains(err.Error(), tc.wantError) || writes != 0 {
					t.Fatalf("error = %v, writes = %d", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("error = %v, writes = %d", err, writes)
			}
			if sourceReads != tc.wantSourceReads {
				t.Fatalf("source reads = %d, want %d", sourceReads, tc.wantSourceReads)
			}
		})
	}
}
