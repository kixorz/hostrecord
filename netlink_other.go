//go:build !linux

package main

import "errors"

// NewWatcher is not available off Linux: rtnetlink only exists there. The
// stub keeps the package building and its platform-neutral tests running on
// macOS and other development machines.
func NewWatcher(cfg *Config) (Watcher, error) {
	return nil, errors.New("rtnetlink is only supported on linux")
}
