package cli

import "github.com/your-org/lidless/internal/setup"

// cmdSetup is `lidless setup`: the board part lives in package setup; the laptop-side
// extras (board tools, GitHub login, Claude Code integration) are hooks from here.
func cmdSetup(args []string) error {
	return setup.Run(args, setup.Hooks{
		BoardTools:    setupBoardTools,
		GitHub:        setupGitHub,
		ClaudeInstall: setupClaudeInstall,
	})
}
