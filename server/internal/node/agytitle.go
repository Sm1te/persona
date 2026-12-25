package node

import (
	"context"
	"path/filepath"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"
	"github.com/nwverse/persona/server/internal/proto"
)

// agyStandIn is the title the companion gives a conversation agy has not titled and that has no folder.
const agyStandIn = "Antigravity"

type agyTitleBook = panebind.AgyTitleBook

// agyPaneTitle titles s, the row of an agy pane, after conversation, the pane's conversation ("" while not known).
// Persona's own sourced agent-start-*.sh shell title is always cleared, and a Persona-started pane falls back to its
// start's first prompt while agy has not provided a companion, metadata or transcript title yet.
func (n *Node) agyPaneTitle(s *proto.Session, conversation string) {
	n.agyPaneTitleIn(s, conversation, nil)
}

func (n *Node) agyPaneTitleIn(s *proto.Session, conversation string, pass *codexListPass) bool {
	if isStartScriptTitle(s.Title) {
		s.Title = ""
	}
	if conversation != "" {
		if r, _, ok := n.runtimes.rowOf(agyAgent + "-" + conversation); ok && r.Title != "" && (r.TitleManual || !panebind.IsStandInTitle(r, agyStandIn)) {
			s.Title, s.TitleManual, s.TitleSource = r.Title, r.TitleManual, r.TitleSource
			return true
		}
		if title := n.agyNativeTitleIn(conversation, pass); title != "" {
			s.Title, s.TitleManual, s.TitleSource = title, false, proto.TitleSourceUnknown
			return true
		}
		if u, ok := n.agyTranscriptMetaForList(conversation, pass); ok {
			if title := promptTitle(u.First()); title != "" {
				s.Title, s.TitleManual, s.TitleSource = title, false, proto.TitleSourcePrompt
				return true
			}
		}
	}
	if n.state != nil {
		if st, ok := n.state.get(s.SessionID); ok && st.StartTitle != "" &&
			(s.Title == "" || s.Title == agyAgent || (s.Cwd != "" && s.Title == filepath.Base(s.Cwd))) {
			s.Title, s.TitleManual, s.TitleSource = st.StartTitle, false, proto.TitleSourcePrompt
			return true
		}
	}
	return false
}

// syncAgyHerdrTitle propagates a resolved non-stand-in Antigravity conversation or manual title to Herdr via
// agent.rename so Herdr displays readable names for agy panes (which emit no OSC terminal title).
func (n *Node) syncAgyHerdrTitle(id, pane, conversation string, s proto.Session) {
	ref := host.ParsePane(pane)
	if pane == "" || ref.Kind != host.Herdr {
		return
	}
	title := panebind.AgyHerdrSyncTitle(s, agyStandIn, agyAgent, isStartScriptTitle)
	if title == "" {
		return
	}
	h, _, err := n.paneHost(pane)
	launch, ok := h.(host.Launcher)
	if err != nil || !ok {
		return
	}
	n.agyHerdrTitles.SyncAsync(pane, id, conversation, title, func(curID, curConv string) bool {
		a, ok := n.agent(curID)
		return ok && a.Agent == agyAgent && a.PaneID == pane && (curConv == "" || n.agyConversation(curID, pane) == curConv)
	}, func(ctx context.Context, name string) error {
		return launch.NameAgent(ctx, ref, name)
	})
}

// agyNativeTitle is agy's own title for conversation, "" while it has none or its metadata cannot be read.
func (n *Node) agyNativeTitle(conversation string) string {
	return n.agyNativeTitleIn(conversation, nil)
}

func (n *Node) agyNativeTitleIn(conversation string, pass *codexListPass) string {
	var passBooks *map[string]*agyTitleBook
	if pass != nil {
		passBooks = &pass.agyTitleBooks
	}
	return panebind.AgyResolveNativeTitle(
		filepath.Join(n.agyRootKnownFor(conversation), filepath.FromSlash(panebind.MetadataRelPath)), conversation, panebind.MetadataMaxBytes, passBooks,
		func(path string) *agyTitleBook { n.mu.Lock(); defer n.mu.Unlock(); return n.agyTitles[path] },
		func(path string, book *agyTitleBook) {
			n.mu.Lock()
			if n.agyTitles == nil {
				n.agyTitles = map[string]*agyTitleBook{}
			}
			n.agyTitles[path] = book
			n.mu.Unlock()
		}, sameAgyFile,
	)
}
