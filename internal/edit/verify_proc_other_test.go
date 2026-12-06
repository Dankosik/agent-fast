//go:build !unix

package edit

import "testing"

func assertPIDTerminated(t *testing.T, _ int) {
	t.Helper()
}
