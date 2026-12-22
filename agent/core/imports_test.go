package core_test

import (
	"testing"

	"github.com/syedshariq-a/harness/internal/importcheck"
)

func TestCoreImports(t *testing.T) {
	importcheck.Allow(t,
		"github.com/syedshariq-a/harness/provider",
		"encoding/json", "errors", "fmt", "slices", "sort", "strings")
}
