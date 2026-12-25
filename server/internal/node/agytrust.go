package node

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"
)

// agy's folder-trust dialog, start notice, welcome screen, and overlay clearing live in
// server/internal/node/agentexec/agy/panebind/startup.go; this file adapts Node's pane/host
// operations into panebind.TrustPorts.

// agyTrustWait bounds how long a start watches agy's pane for the dialog before the first message goes in; agyInitWait
// bounds how long it waits after the skeleton input box appears for herdr to stop reporting status unknown while agy
// finishes loading its model and start notices; agyTrustPoll is how often it looks (variables for tests).
var (
	agyTrustWait = 15 * time.Second
	agyInitWait  = 8 * time.Second
	agyTrustPoll = 300 * time.Millisecond
)

// agyWelcomeGrace lets a transient first-run screen clear before the node acts on it (#19638). A variable for tests.
var agyWelcomeGrace = 5 * time.Second

// One start can see the same welcome screen before and after the host registers the process.
type agyWelcomeWatch = panebind.WelcomeWatch

func agyEligibilityRefusal(ctx context.Context) error {
	return refusal(notDelivered, i18n.T(i18n.From(ctx), "rpc-errors.agy_eligibility"), map[string]any{
		"reason": "agy_eligibility", "retryable": false,
	})
}

func (n *Node) agyTrustPorts(exited *paneStartExit) panebind.TrustPorts {
	return panebind.TrustPorts{
		Agent:        agyAgent,
		TrustWait:    agyTrustWait,
		InitWait:     agyInitWait,
		TrustPoll:    agyTrustPoll,
		WelcomeGrace: agyWelcomeGrace,
		ReadPane: func(ctx context.Context, pane string) (string, error) {
			return n.readPane(ctx, pane, "visible", 40)
		},
		SendKeys: n.sendKeys,
		PaneStatus: func(ctx context.Context, pane string) (string, string, bool) {
			a, err := n.paneAgent(ctx, pane)
			if err != nil || a == nil {
				return "", "", false
			}
			return a.Agent, a.AgentStatus, true
		},
		CheckExit: func(ctx context.Context, pane, text string) error {
			return exited.check(ctx, n, pane, "Antigravity", text)
		},
		StartupError: func(text string) string {
			return startupErrorLine(text, "CLI error:", "error: invalid model selection", "Error: invalid model selection",
				"Error: Antigravity", "Invalid effort:", "Unknown model:")
		},
		EligibilityErr: agyEligibilityRefusal,
	}
}

func (n *Node) agyTrustFolder(ctx context.Context, pane string, exited *paneStartExit, welcome *agyWelcomeWatch) error {
	return panebind.TrustFolder(ctx, pane, welcome, n.agyTrustPorts(exited))
}

func (n *Node) checkAgyStartup(ctx context.Context, pane, text string, exited *paneStartExit, welcome *agyWelcomeWatch) error {
	return panebind.CheckStartup(ctx, pane, text, welcome, n.agyTrustPorts(exited))
}

func (n *Node) agyClearOverlay(ctx context.Context, pane, text string) error {
	return panebind.ClearOverlay(ctx, pane, text, n.agyTrustPorts(nil))
}
