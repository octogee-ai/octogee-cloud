package voice

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestNativeVoiceMarksTheArchiveIncompleteWhenTheFinalDrainDoesNotFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const key = "agent:octogee-alice-coach:mattermost:channel:conversation"
		f, upstream := startNativeTalkFixture(t, "octogee-alice-coach", key, nil)
		waitForNativeReady(t, f, upstream)
		started := time.Now()
		if err := f.session.Finalize(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != 5*time.Second {
			t.Fatalf("final drain took %s", elapsed)
		}
		if entries, truncated := f.session.Archive(); len(entries) != 0 || !truncated {
			t.Fatalf("archive %v truncated=%v", entries, truncated)
		}
	})
}
