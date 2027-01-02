package cmd

import (
	appnotify "github.com/term-llm/term-llm/internal/app/notify"
	"github.com/term-llm/term-llm/internal/cli"
)

var notifyWebCmd = &cli.Command{
	Use:               "web <message>",
	Short:             "Send a Web Push notification to all subscribed browsers",
	Args:              validateNotifyMessage,
	ValidArgsFunction: cli.NoFileCompletions,
	RunE:              runNotifyWeb,
}

func init() {
	notifyCmd.AddCommand(notifyWebCmd)
}

func runNotifyWeb(cmd *cli.Command, args []string) error {
	return appnotify.RunWeb(cmd.Context(), notifyDeps(), appnotify.WebOptions{
		Message: args[0],
		Stderr:  cmd.ErrOrStderr(),
	})
}
