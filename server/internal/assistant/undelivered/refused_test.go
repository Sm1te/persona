package undelivered

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func refused(t *testing.T, c *Component, m assistantwire.RewindHeld) {
	t.Helper()
	raw, err := json.Marshal(assistantwire.HeldRefused{SessionID: "conv1", Message: m, Reason: "the file is gone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.KeepRefused(context.Background(), "server", raw); err != nil {
		t.Fatal(err)
	}
}

// A message its conversation refuses for good after a rewind shows as not delivered with why, waits for the owner and lets newer
// ones pass. A Retry sends it under an id the conversation has not taken yet.
func TestRefusedAfterARewindWaitsForTheOwner(t *testing.T) {
	c, _ := newBook(t)
	m := assistantwire.RewindHeld{Text: "read the notes", ClientMsgID: "msg-1", Images: []proto.Image{{Mime: "image/png", Data: "aGk="}}}
	refused(t, c, m)
	refused(t, c, m) // the node did not hear the answer
	views, ok := c.Views(context.Background())
	if !ok || len(views["conv1"]) != 1 {
		t.Fatalf("kept %+v (%v)", views, ok)
	}
	got := views["conv1"][0].Shown()
	if got.State != proto.UndeliveredFailed || got.DeleteOnly || got.Text != "read the notes" || got.Images != 1 || got.NextAt != nil ||
		got.ID == "msg-1" || !strings.Contains(got.Error, "the file is gone") {
		t.Fatalf("shown as %+v", got)
	}
	newer := assistantwire.SendParams{MachineID: "server", SessionID: "conv1", Params: map[string]any{"text": "and then", "client_msg_id": "msg-2"}}
	if c.HasWaiting("conv1") || c.KeepsBehind(context.Background(), newer) {
		t.Fatal("a newer message waits behind it")
	}
	c.RunKeptPass(context.Background(), time.Now().Add(time.Hour))
	if !c.HasKept(context.Background(), "conv1", got.ID) {
		t.Fatal("it was sent by itself")
	}
}

// Somebody else's message can only be deleted: a Retry would send it as the owner's.
func TestRefusedMessageOfSomebodyElseIsDeleteOnly(t *testing.T) {
	for name, m := range map[string]assistantwire.RewindHeld{
		"task supervision":     {Text: "a", Supervision: true, ClientMsgID: "msg-1"},
		"another conversation": {Text: "a", OnceID: "once-1"},
		"no id":                {Text: "a"},
		"the hub's own":        {Text: "a", ClientMsgID: "wait_1"},
	} {
		c, _ := newBook(t)
		refused(t, c, m)
		if views, _ := c.Views(context.Background()); len(views["conv1"]) != 1 || !views["conv1"][0].Shown().DeleteOnly {
			t.Fatalf("%s: kept %+v", name, views)
		}
	}
}
