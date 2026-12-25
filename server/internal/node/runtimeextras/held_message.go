package runtimeextras

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/wireids"
)

// Hold is the message in carries, held until a rewind is done.
func (in TurnInput) Hold(text string, images []proto.Image, supervision bool, skillOwner string) assistantwire.RewindHeld {
	return assistantwire.RewindHeld{Text: text, Images: images, Supervision: supervision, SkillOwner: skillOwner, ClientMsgID: wireids.ClientMsgID(in.clientMsgID), OnceID: in.onceID}
}

// HeldTurnInput is m as its first send named it.
func HeldTurnInput(m assistantwire.RewindHeld) TurnInput {
	return InputNamed(string(m.ClientMsgID), m.OnceID)
}

type sendingHeldKey struct{}

// SendingHeld says ctx is a held message's send (SendHeld), which waits for none of them.
func SendingHeld(ctx context.Context) bool { return ctx.Value(sendingHeldKey{}) == true }

// PopHeld takes the first message out of held: it went in, or never will.
func PopHeld(held *[]assistantwire.RewindHeld) bool {
	if len(*held) == 0 {
		return false
	}
	*held = slices.Clone((*held)[1:])
	return true
}

// SendHeld sends conversation session its held messages, the first of next each time, while the connection conn lasts (nil: the
// node never served). A message that went in is out of next once send returns. drop takes out the first one without sending it:
// Persona's own automatic "Continue", since the rewind cut or stopped the turn it is for and nobody's words are lost with it, and
// one the conversation refuses for good, once the manager on peer has it for the owner to see, so that the ones behind it can go in.
func SendHeld(conn context.Context, peer *rpc.Peer, session string, next func() []assistantwire.RewindHeld, send func(context.Context, assistantwire.RewindHeld) error, drop func()) error {
	if conn == nil {
		conn = context.Background()
	}
	one := func(m assistantwire.RewindHeld) error {
		if strings.HasPrefix(string(m.ClientMsgID), "model-retry:") {
			drop()
			return nil
		}
		ctx, cancel := context.WithTimeout(context.WithValue(conn, sendingHeldKey{}, true), 150*time.Second) // as a lost task's message
		defer cancel()
		err := send(ctx, m)
		if err == nil || !heldRefused(err) {
			return err
		}
		if kept := keepHeldRefused(ctx, peer, session, m, err); kept != nil {
			return errors.Join(err, kept)
		}
		drop()
		return nil
	}
	for held := next(); len(held) > 0 && conn.Err() == nil; held = next() {
		if err := one(held[0]); err != nil {
			return err
		}
	}
	return nil
}

// heldRefused says err refuses the message itself, and would every time: the conversation takes no more input, a file or skill
// it names is gone, or the refusal says that a retry does not help. Anything else (a start that failed, a manager that does not
// answer) passes, and the message waits.
func heldRefused(err error) bool {
	var re *rpc.Error
	if !errors.As(err, &re) {
		return false
	}
	switch re.Code {
	case "conversation_retired", "file_unavailable", "skill_unavailable", proto.CodeLauncherIncompatible:
		return true
	}
	var data struct {
		Retryable *bool `json:"retryable"`
	}
	return json.Unmarshal(re.Data, &data) == nil && data.Retryable != nil && !*data.Retryable
}

// keepHeldRefused gives the manager on peer the message m that conversation session refuses with why, for the owner to see.
func keepHeldRefused(ctx context.Context, peer *rpc.Peer, session string, m assistantwire.RewindHeld, why error) error {
	if peer == nil {
		return errors.New("no manager to keep the refused message")
	}
	var re *rpc.Error
	reason := why.Error()
	if errors.As(why, &re) {
		reason = re.Message
	}
	q := assistantwire.HeldRefused{SessionID: wireids.SessionID(session), Message: m, Reason: reason}
	if err := peer.Call(ctx, assistantwire.NodeHeldRefused, q, nil); err != nil {
		return fmt.Errorf("the manager did not keep the refused message: %w", err)
	}
	return nil
}
