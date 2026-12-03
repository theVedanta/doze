package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/your-org/lidless/internal/cli"
	"github.com/your-org/lidless/internal/daemon"
	"github.com/your-org/lidless/internal/mcp"
	"github.com/your-org/lidless/internal/setup"
)

func main() {
	args := os.Args[1:]
	var err error
	switch {
	case len(args) > 0 && args[0] == "daemon":
		err = daemon.Run(args[1:])
	case len(args) > 0 && args[0] == "rpc":
		err = daemon.RPCClient(os.Stdin, os.Stdout)
	case len(args) > 0 && args[0] == "mcp":
		err = mcp.Run(os.Stdin, os.Stdout)
	case len(args) > 0 && args[0] == "setup":
		err = setup.Run(args[1:])
	default:
		err = cli.Main(args)
	}
	if err != nil {
		if errors.Is(err, cli.ErrSilent) {
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "q:", err)
		os.Exit(1)
	}
}
