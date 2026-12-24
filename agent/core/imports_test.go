package core_test

import (
	"testing"

	"github.com/hellosyed/harness/internal/importcheck"
)

func TestCoreImports(t *testing.T) {
	importcheck.Allow(t,
		"github.com/hellosyed/harness/provider",
		"encoding/json", "errors", "fmt", "slices", "sort", "strings")
}
