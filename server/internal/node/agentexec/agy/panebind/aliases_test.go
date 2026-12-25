package panebind_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestApplyConversationAliases(t *testing.T) {
	const (
		agent    = "agy"
		convRow  = "agy-" + migPbTestID
		otherRow = "agy-" + migPbOtherTestID
	)

	t.Run("cap_and_skip_listed_panes", func(t *testing.T) {
		var earlier []string
		for i := 20; i >= 1; i-- {
			earlier = append(earlier, fmt.Sprintf("agy-w1-p%d", i))
		}
		list := []proto.Session{
			{SessionID: convRow, Agent: agent},
			{SessionID: "agy-w1-p19", Agent: agent},
		}
		panebind.ApplyConversationAliases(list, nil, map[string][]string{migPbTestID: earlier}, agent, 8)
		want := []string{"agy-w1-p20", "agy-w1-p18", "agy-w1-p17", "agy-w1-p16", "agy-w1-p15", "agy-w1-p14", "agy-w1-p13", "agy-w1-p12"}
		if got := list[0].Aliases(); !slices.Equal(got, want) {
			t.Fatalf("aliases = %v, want %v", got, want)
		}
		if got := list[1].Aliases(); got != nil {
			t.Fatalf("listed pane row named aliases %v", got)
		}
	})

	t.Run("pane_row_names_native_and_two_panes_omit_companion_alias", func(t *testing.T) {
		list := []proto.Session{
			{SessionID: "agy-w1-p1", Agent: agent},
			{SessionID: "agy-w1-p2", Agent: agent},
			{SessionID: otherRow, Agent: agent},
		}
		panebind.ApplyConversationAliases(
			list,
			map[string]string{"agy-w1-p1": migPbTestID, "agy-w1-p2": migPbTestID},
			map[string][]string{migPbOtherTestID: {"agy-w1-p9"}},
			agent,
			8,
		)
		if got := list[0].Aliases(); got != nil {
			t.Fatalf("conflicted pane 1 got aliases %v", got)
		}
		if got := list[1].Aliases(); got != nil {
			t.Fatalf("conflicted pane 2 got aliases %v", got)
		}
		if got := list[2].Aliases(); !slices.Equal(got, []string{"agy-w1-p9"}) {
			t.Fatalf("other row aliases = %v, want [agy-w1-p9]", got)
		}
	})
}
