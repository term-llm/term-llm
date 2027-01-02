package cmd

import (
	appnotify "github.com/term-llm/term-llm/internal/app/notify"
	"github.com/term-llm/term-llm/internal/cli"
)

var notifyAppCmd = &cli.Command{
	Use:               "app <message>",
	Short:             "Send a Web Push notification to all subscribed apps",
	Args:              validateNotifyMessage,
	ValidArgsFunction: cli.NoFileCompletions,
	RunE:              runNotifyApp,
}

func init() {
	notifyCmd.AddCommand(notifyAppCmd)
}

func runNotifyApp(cmd *cli.Command, args []string) error {
	return appnotify.RunApp(cmd.Context(), notifyDeps(), appnotify.AppOptions{
		Message: args[0],
		Stderr:  cmd.ErrOrStderr(),
	})
}
