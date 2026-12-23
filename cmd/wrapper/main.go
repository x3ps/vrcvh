package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"vrcvh/internal/wrapper"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERROR: VRCVH: cannot locate executable")
		os.Exit(1)
	}
	os.Exit(wrapper.Run(context.Background(), os.Args[1:], filepath.Join(filepath.Dir(exe), "vrcvh.toml"), os.Stdout, os.Stderr))
}
