package logicalhistory

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// branchHost is fakeHost with one machine, whose node reports these branches for every conversation.
type branchHost struct {
	fakeHost
	node *branchNode
}

func (h branchHost) PhysicalDevices() ports.Devices { return h.node }

type branchNode struct {
	ports.Devices
	points []proto.BranchPoint
}

func (n *branchNode) CallNode(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"branches": n.points})
}

func TestBranchesSuppressInterruptOnlyVersions(t *testing.T) {
	node := &branchNode{points: []proto.BranchPoint{
		{RootUUID: "interrupted-empty", AnchorUUID: "anchor", SupersededUUID: "current"},
		{RootUUID: "interrupted-identical", AnchorUUID: "anchor", SupersededUUID: "current", Preview: "Current prompt", ItemCount: 2},
		{RootUUID: "interrupted-partial", AnchorUUID: "anchor", SupersededUUID: "current", Preview: "Other prompt", ItemCount: 3},
		{RootUUID: "empty-manual", AnchorUUID: "anchor", SupersededUUID: "current", Manual: true},
	}}
	c := New(branchHost{fakeHost{platformtest.NewBase(t)}, node}, nil)
	ctx := t.Context()
	if _, err := c.SnapshotBranch(ctx, db.ConversationBranchSnapshot{
		ID: "br_empty", GroupID: "bg_edit", MachineID: "server", SessionID: "agent-1",
		AnchorItemID: "anchor#0", ReplacedItemID: "empty#0", Kind: proto.BranchKindRewind,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CommitPendingBranch(ctx, "br_empty"); err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"session_id":"agent-1","limit":80}`)
	page := json.RawMessage(`{"history":"h1.r4","items":[
		{"id":"anchor#0","seq":1,"role":"assistant","kind":"text","text":"Previous reply"},
		{"id":"current#0","seq":8,"role":"user","kind":"text","text":"Current prompt"}
	]}`)
	if got := c.OverlayBranches(ctx, "server", params, page); !bytes.Equal(got, page) {
		t.Fatalf("interrupt-only branches changed the page: %s", got)
	}
	node.points = append(node.points, proto.BranchPoint{
		RootUUID: "edited", AnchorUUID: "anchor", SupersededUUID: "current", Preview: "Original prompt", ItemCount: 1, Manual: true,
	})
	var projected struct {
		Items []proto.Item `json:"items"`
	}
	if err := json.Unmarshal(c.OverlayBranches(ctx, "server", params, page), &projected); err != nil {
		t.Fatal(err)
	}
	group := projected.Items[1].BranchGroup
	if group == nil || group.CurrentIndex != 2 || group.Total != 2 || group.Versions[0].BranchID != "node:edited" {
		t.Fatalf("expected only the recorded edit, got %+v", group)
	}
}

// The computer answers a preview by its own transcript's id; the conversation names it under the active segment. What else the
// preview says goes through as it is, fields this version does not know included.
func TestPublicRewindPreviewNamesTheActiveSegment(t *testing.T) {
	c := New(branchHost{fakeHost{platformtest.NewBase(t)}, &branchNode{}}, nil)
	public := func(method string, active logwire.Segment, raw json.RawMessage) json.RawMessage {
		return c.PublicRewindPreview(t.Context(), method, "server", "chat", active, raw)
	}
	raw := json.RawMessage(`{"later":true,"target_item_id":"u2#0","turns":3}`)
	first := logwire.Segment{ID: "seg1", Ordinal: 1}
	if got := public(assistantwire.DeviceSessionRewindPreview, first, raw); !bytes.Equal(got, raw) {
		t.Fatalf("the first segment: %s", got)
	}
	var got struct {
		TargetItemID string `json:"target_item_id"`
		Turns        int    `json:"turns"`
		Later        bool   `json:"later"`
	}
	second := logwire.Segment{ID: "seg2", Ordinal: 2}
	if err := json.Unmarshal(public(assistantwire.DeviceSessionRewindPreview, second, raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.TargetItemID != proto.SegmentItemID("seg2", "u2#0") || got.Turns != 3 || !got.Later {
		t.Fatalf("a later segment: %+v", got)
	}
	if got := public(assistantwire.DeviceSessionRewind, second, raw); !bytes.Equal(got, raw) {
		t.Fatalf("another method's answer: %s", got)
	}
	if odd := json.RawMessage(`[]`); !bytes.Equal(public(assistantwire.DeviceSessionRewindPreview, second, odd), odd) {
		t.Fatal("an answer of another shape was changed")
	}
}
