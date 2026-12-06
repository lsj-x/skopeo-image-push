package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

// Version 版本号（构建时可用 -ldflags "-X skopeo-image-push/cmd.Version=x.y.z" 注入）
var Version = "1.0.0"

// VersionCmd represents the version command
var VersionCmd = &cobra.Command{
	Use:   "version",
	Short: "显示当前版本",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println("skopeo-image-push", Version)
	},
}
