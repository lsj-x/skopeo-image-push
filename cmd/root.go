package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var RootCmd = &cobra.Command{
	Use:   "skopeo-image-push",
	Short: "镜像 UI 上传与可视化管理工具（服务端 skopeo 推送）",
}

func Execute() {
	if err := RootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	RootCmd.AddCommand(VersionCmd)
	RootCmd.AddCommand(ServerCmd)
}
