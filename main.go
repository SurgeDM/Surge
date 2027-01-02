package main

//go:generate go run github.com/tc-hib/go-winres@v0.3.3 make --in packaging/windows/winres.json --arch amd64,arm64,386

import (
	"os"

	"github.com/SurgeDM/Surge/cmd"
)

func main() {
	os.Exit(cmd.Run(os.Args[1:], os.Stdout, os.Stderr))
}
