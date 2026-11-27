package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hexops/gotextdiff"
	"github.com/hexops/gotextdiff/span"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
)

func TestCapabilitiesOfferDeltaCheckpointsAndBatchEncryption(t *testing.T) {
	e := newEnv(t)
	var resp apitype.CapabilitiesResponse
	if code := e.call(0, "GET", "/api/capabilities", "", nil, &resp); code != 200 {
		t.Fatalf("capabilities: %d", code)
	}
	caps, err := resp.Parse() // exactly as the CLI parses them
	if err != nil {
		t.Fatal(err)
	}
	if caps.DeltaCheckpointUpdates == nil || caps.DeltaCheckpointUpdates.CheckpointCutoffSizeBytes <= 0 {
		t.Fatalf("delta checkpoints not offered: %+v", caps)
	}
	if !caps.BatchEncryption {
		t.Fatal("batch encryption not offered")
	}
}

func sum(b string) string { h := sha256.Sum256([]byte(b)); return hex.EncodeToString(h[:]) }

// replace returns an edit replacing old (which must occur once in base) with new.
func replace(t *testing.T, base, old, repl string) json.RawMessage {
	t.Helper()
	i := strings.Index(base, old)
	if i < 0 {
		t.Fatalf("%q not in base", old)
	}
	edits := []gotextdiff.TextEdit{{Span: span.New("", span.NewPoint(1, 0, i), span.NewPoint(1, 0, i+len(old))), NewText: repl}}
	b, err := json.Marshal(edits)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const deployA = `{"version":3,"deployment":{"manifest":{"time":"2026-01-01T00:00:00Z","magic":"m","version":"v"},"resources":[{"urn":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev","custom":false,"type":"pulumi:pulumi:Stack","outputs":{"marker":"first"}}]}}`

func TestDeltaCheckpointsApplyToTheLastSavedText(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	id, lease := e.startUpdate(stack)
	base := stack + "/update/" + id

	if code := e.call(0, "PATCH", base+"/checkpointverbatim", lease, apitype.PatchUpdateVerbatimCheckpointRequest{
		Version: 3, UntypedDeployment: json.RawMessage(deployA), SequenceNumber: 1}, nil); code >= 300 {
		t.Fatalf("verbatim: %d", code)
	}
	deployB := strings.Replace(deployA, `"first"`, `"second"`, 1)
	delta := apitype.PatchUpdateCheckpointDeltaRequest{Version: 3, CheckpointHash: sum(deployB), SequenceNumber: 2,
		DeploymentDelta: replace(t, deployA, `"first"`, `"second"`)}
	if code := e.call(0, "PATCH", base+"/checkpointdelta", lease, delta, nil); code >= 300 {
		t.Fatalf("delta: %d", code)
	}
	// A retry of the same delta (e.g. after a timeout) is harmless.
	if code := e.call(0, "PATCH", base+"/checkpointdelta", lease, delta, nil); code >= 300 {
		t.Fatalf("retried delta: %d", code)
	}
	e.complete(stack, id, lease)
	if dep, _ := e.exported(stack, -1); !strings.Contains(dep, `"second"`) || strings.Contains(dep, `"first"`) {
		t.Fatalf("state after delta: %s", dep)
	}
}

func TestBadDeltasAreRejectedSoTheCLIFallsBackToAFullCheckpoint(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	id, lease := e.startUpdate(stack)
	base := stack + "/update/" + id

	// No base text yet: a delta can't be applied.
	if code := e.call(0, "PATCH", base+"/checkpointdelta", lease, apitype.PatchUpdateCheckpointDeltaRequest{
		Version: 3, CheckpointHash: sum("x"), SequenceNumber: 1, DeploymentDelta: json.RawMessage(`[]`)}, nil); code < 400 {
		t.Fatalf("delta without a base: %d, want an error", code)
	}
	e.call(0, "PATCH", base+"/checkpointverbatim", lease, apitype.PatchUpdateVerbatimCheckpointRequest{
		Version: 3, UntypedDeployment: json.RawMessage(deployA), SequenceNumber: 1}, nil)

	// The hash doesn't match the result: rejected, and the saved state is untouched.
	if code := e.call(0, "PATCH", base+"/checkpointdelta", lease, apitype.PatchUpdateCheckpointDeltaRequest{
		Version: 3, CheckpointHash: sum("something else"), SequenceNumber: 2,
		DeploymentDelta: replace(t, deployA, `"first"`, `"wrong"`)}, nil); code < 400 {
		t.Fatalf("delta with a bad hash: %d, want an error", code)
	}
	// The CLI then sends the full checkpoint with the same sequence number.
	deployC := strings.Replace(deployA, `"first"`, `"fallback"`, 1)
	if code := e.call(0, "PATCH", base+"/checkpointverbatim", lease, apitype.PatchUpdateVerbatimCheckpointRequest{
		Version: 3, UntypedDeployment: json.RawMessage(deployC), SequenceNumber: 2}, nil); code >= 300 {
		t.Fatalf("fallback verbatim: %d", code)
	}
	e.complete(stack, id, lease)
	if dep, _ := e.exported(stack, -1); !strings.Contains(dep, `"fallback"`) {
		t.Fatalf("state: %s", dep)
	}
}
