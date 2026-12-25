package panebind

import (
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// ConversationAliases retains the native conversation name and recent panes
// whose names are not claimed by a current row.
func ConversationAliases(have []string, native string, earlier []string, listed map[string]int, limit int) []string {
	var names []string
	if _, present := listed[native]; !present {
		names = append(names, native)
	}
	for _, id := range earlier {
		if _, present := listed[id]; !present && len(names) < limit {
			names = append(names, id)
		}
	}
	all := slices.Clip(have)
	for _, id := range names {
		if !slices.Contains(have, id) {
			all = append(all, id)
		}
	}
	return all
}

// ApplyConversationAliases attaches conversation aliases onto each listed row in list, given the current pane-to-conversation
// mapping and earlier pane rows grouped by conversation. When two live panes claim the same conversation, neither pane row
// receives the companion's native id as an alias.
func ApplyConversationAliases(list []proto.Session, panes map[string]string, earlier map[string][]string, agent string, limit int) {
	if len(panes) == 0 && len(earlier) == 0 {
		return
	}
	prefix := agent + "-"
	listed := map[string]int{}
	for i := range list {
		if id := list[i].SessionID; strings.HasPrefix(id, prefix) {
			listed[id] = i
		}
	}
	paneOf := make(map[string]string, len(panes)) // conversation -> the pane row showing it ("" when two do)
	for id, conversation := range panes {
		if _, two := paneOf[conversation]; two {
			id = ""
		}
		paneOf[conversation] = id
		if _, ok := earlier[conversation]; !ok {
			if earlier == nil {
				earlier = map[string][]string{}
			}
			earlier[conversation] = nil
		}
	}
	for conversation, before := range earlier {
		own := prefix + conversation
		row, ownListed := listed[own] // the companion's row when it is listed, else the pane's
		if !ownListed {
			var ok bool
			if row, ok = listed[paneOf[conversation]]; !ok {
				continue // the conversation is not listed
			}
		}
		s := &list[row]
		s.SetAliases(ConversationAliases(s.Aliases(), own, before, listed, limit))
	}
}
