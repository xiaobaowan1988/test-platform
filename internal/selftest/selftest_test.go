package selftest

import (
	"context"
	"testing"
)

func TestPlatformReachesCorrectVerdicts(t *testing.T) {
	out, err := Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 20 {
		t.Fatalf("corpus shrank to %d checks", len(out))
	}
	if text, ok := Summary(out); !ok {
		t.Fatal("\n" + text)
	}
}
