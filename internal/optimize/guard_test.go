package optimize

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunRejectsSameInputAndOutputDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "warcs")
	err := Run(context.Background(), Config{
		DataDir: t.TempDir(),
		InDir:   dir,
		OutDir:  dir,
	})
	if err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("expected in/out guard error, got %v", err)
	}
}
