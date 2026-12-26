package main

import (
	"os"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
	"github.com/tacplus-dev/operator/pkg/helm"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "replacement-directory" {
		if len(os.Args) != 3 || os.Args[2] != "create" && os.Args[2] != "verify" {
			os.Exit(1)
		}
		if replacementDirectory(helm.KernelDataMount, os.Args[2] == "create") != nil ||
			os.WriteFile("/dev/termination-log", []byte("replacement-directory "+os.Args[2]), 0600) != nil {
			os.Exit(1)
		}
		return
	}
	if err := bootstrap.Execute(); err != nil {
		os.Exit(1)
	}
}
