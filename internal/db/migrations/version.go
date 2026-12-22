package migrations

import (
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

// HighestVersion returns the highest NNNNN_*.sql version found in the given
// migrations FS. Used by the readiness check, the backup/restore version
// gate, and anywhere else that needs to know "what schema version does this
// binary expect."
func HighestVersion(migFS fs.FS) (int64, error) {
	entries, err := fs.ReadDir(migFS, ".")
	if err != nil {
		return 0, err
	}
	var max int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		idx := strings.IndexByte(e.Name(), '_')
		if idx <= 0 {
			continue
		}
		v, err := strconv.ParseInt(e.Name()[:idx], 10, 64)
		if err != nil {
			continue
		}
		if v > max {
			max = v
		}
	}
	return max, nil
}

// Highest returns HighestVersion against the embedded FS. Convenience for
// the common case where the caller is using the package-local migrations.
func Highest() (int64, error) {
	return HighestVersion(FS)
}

// NoTransactionAfter returns, in order, the versions above current in migFS
// whose file carries goose's `-- +goose NO TRANSACTION` annotation: the
// migrations an upgrade from current runs outside a transaction (CREATE
// INDEX CONCURRENTLY), which can wait a long time for older transactions.
// The annotation is matched as goose's parser does: a line starting with
// "--" (no leading whitespace), "+goose", then NO TRANSACTION in any case.
func NoTransactionAfter(migFS fs.FS, current int64) ([]int64, error) {
	entries, err := fs.ReadDir(migFS, ".")
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		idx := strings.IndexByte(e.Name(), '_')
		if idx <= 0 {
			continue
		}
		v, err := strconv.ParseInt(e.Name()[:idx], 10, 64)
		if err != nil || v <= current {
			continue
		}
		body, err := fs.ReadFile(migFS, e.Name())
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimRight(line, " \t\r")
			if !strings.HasPrefix(line, "--") {
				continue
			}
			cmd := strings.TrimSpace(strings.ReplaceAll(line, "--", ""))
			cmd, ok := strings.CutPrefix(cmd, "+goose")
			if ok && strings.EqualFold(strings.TrimSpace(cmd), "NO TRANSACTION") {
				out = append(out, v)
				break
			}
		}
	}
	slices.Sort(out)
	return out, nil
}
