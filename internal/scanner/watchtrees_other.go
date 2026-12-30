//go:build !windows

package scanner

import "log/slog"

func newTreeWatcher(logger *slog.Logger) (treeWatcher, error) { return newEveryFolder(logger) }
