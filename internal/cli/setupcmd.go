package cli

import (
	"io"
	"os"

	"github.com/theVedanta/lidless/internal/setup"
)

// cmdSetup is `lidless setup`: the board part lives in package setup; the laptop-side
// extras (board tools, GitHub login, Claude Code integration) are hooks from here.
func cmdSetup(args []string) error {
	return setup.Run(args, setup.Hooks{
		BoardTools:    setupBoardTools,
		GitHub:        setupGitHub,
		ClaudeInstall: setupClaudeInstall,
	})
}

// cmdUninstall is `lidless uninstall`: board via package setup, laptop Claude Code here.
func cmdUninstall(args []string) error {
	return setup.Uninstall(args, func() error {
		claudeOut = io.Discard
		defer func() { claudeOut = os.Stdout }()
		return claudeUninstall()
	})
}
