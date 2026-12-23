package main

import (
	_ "embed"
	"errors"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"vrcvh/internal/credentials"
)

//go:embed config.example.toml
var exampleConfig string

func initConfig(cmd *cobra.Command, _ []string) error {
	path := serverConfigPath(cmd)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := credentials.CreatePrivate(path)
	if err != nil {
		return err
	}
	created, err := f.Stat()
	if err == nil {
		_, err = f.WriteString(exampleConfig)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		// Don't unlink a replacement at the same path after a failed write.
		if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(created, current) {
			return errors.Join(err, os.Remove(path))
		}
		return err
	}
	return printResult(cmd, path)
}
