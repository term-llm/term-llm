package cmd

import (
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/cli"
)

var (
	memoryImagesLimit  int
	memoryImagesOffset int
	memoryImagesJSON   bool
)

var memoryImagesCmd = &cli.Command{
	Use:   "images",
	Short: "Browse and search generated images",
	RunE: func(cmd *cli.Command, args []string) error {
		return cmd.Help()
	},
}

var memoryImagesListCmd = &cli.Command{
	Use:   "list",
	Short: "List generated images (newest first)",
	RunE:  runMemoryImagesList,
}

var memoryImagesSearchCmd = &cli.Command{
	Use:   "search <query>",
	Short: "Search generated images by prompt",
	Args:  cli.MinimumNArgs(1),
	RunE:  runMemoryImagesSearch,
}

func init() {
	memoryImagesListCmd.Flags().IntVar(&memoryImagesLimit, "limit", 20, "Maximum number of results")
	memoryImagesListCmd.Flags().IntVar(&memoryImagesOffset, "offset", 0, "Offset for pagination")
	memoryImagesListCmd.Flags().BoolVar(&memoryImagesJSON, "json", false, "Output as JSON")

	memoryImagesSearchCmd.Flags().IntVar(&memoryImagesLimit, "limit", 10, "Maximum number of results")
	memoryImagesSearchCmd.Flags().BoolVar(&memoryImagesJSON, "json", false, "Output as JSON")

	memoryImagesCmd.AddCommand(memoryImagesListCmd)
	memoryImagesCmd.AddCommand(memoryImagesSearchCmd)
}

func memoryImagesOptions() appmemory.ImagesOptions {
	return appmemory.ImagesOptions{
		Env:    memoryEnv(),
		Limit:  memoryImagesLimit,
		Offset: memoryImagesOffset,
		JSON:   memoryImagesJSON,
	}
}

func runMemoryImagesList(cmd *cli.Command, args []string) error {
	return appmemory.ImagesList(memoryImagesOptions())
}

func runMemoryImagesSearch(cmd *cli.Command, args []string) error {
	return appmemory.ImagesSearch(memoryImagesOptions(), args)
}
