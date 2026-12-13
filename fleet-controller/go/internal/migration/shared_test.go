package migration

import (
	"context"
	"testing"
)

func TestLegacySharedRecovery(t *testing.T) {
	if err := QualifyLegacySharedRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
}
