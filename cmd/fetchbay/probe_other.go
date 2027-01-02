//go:build !linux

package main

import "errors"

func runProbe(string, []string) error {
	return errors.New("media isolation requires Linux Landlock")
}

func limitDecoder() error { return nil }
