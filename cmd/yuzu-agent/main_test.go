package main

import (
	"slices"
	"testing"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/client"
)

func TestSamePlaybackEntryMakesTransportControlsImmediate(t *testing.T) {
	current := client.Playback{
		Current: &client.QueueEntry{EntryID: "entry-1", TrackRef: "local:one"},
		Playing: true,
	}
	paused := current
	paused.Playing = false
	if !samePlaybackEntry(current, paused) {
		t.Fatal("pause for the current entry must bypass track-change debounce")
	}

	different := paused
	different.Current = &client.QueueEntry{EntryID: "entry-2", TrackRef: "local:two"}
	if samePlaybackEntry(current, different) {
		t.Fatal("a track change must remain eligible for debounce")
	}
}

func TestMPVArgsUseLowLatencyAudioBuffers(t *testing.T) {
	args := mpvArgs("/tmp/yuzu-test.sock", "pulse")
	for _, want := range []string{"--audio-buffer=0.05", "--pulse-buffer=20", "--ao=pulse"} {
		if !slices.Contains(args, want) {
			t.Fatalf("mpv args %q do not contain %q", args, want)
		}
	}
}

func TestDriftSyncerIgnoresBufferingAndWaitsForMotion(t *testing.T) {
	var syncer driftSyncer
	syncer.waitForSettlement()
	t0 := time.Unix(0, 0)

	if got := syncer.observe(10_000, 10_000, 1, false, t0); got.seek || got.calibrated {
		t.Fatalf("buffering sample produced a decision: %+v", got)
	}
	if got := syncer.observe(10_000, 10_000, 1, true, t0); got.seek || got.calibrated {
		t.Fatalf("first settled sample produced a decision: %+v", got)
	}
	if got := syncer.observe(10_000, 11_000, 1, true, t0.Add(time.Second)); got.seek || got.calibrated {
		t.Fatalf("frozen sample produced a decision: %+v", got)
	}
	if got := syncer.observe(11_000, 12_000, 1, true, t0.Add(2*time.Second)); !got.seek || got.targetMs != 12_000 {
		t.Fatalf("advancing but audibly late sample was not realigned: %+v", got)
	}
}

func TestDriftSyncerDoesNotRepeatSeekUntilItSettles(t *testing.T) {
	var syncer driftSyncer
	syncer.waitForSettlement()
	t0 := time.Unix(0, 0)

	syncer.observe(8_000, 10_000, 1, true, t0)
	got := syncer.observe(9_000, 11_000, 1, true, t0.Add(time.Second))
	if !got.seek || got.targetMs != 11_000 {
		t.Fatalf("large settled drift did not request alignment: %+v", got)
	}

	for i := 2; i <= 5; i++ {
		got = syncer.observe(9_000, int64(10_000+i*1_000), 1, true, t0.Add(time.Duration(i)*time.Second))
		if got.seek || got.calibrated {
			t.Fatalf("frozen post-seek sample %d produced a decision: %+v", i, got)
		}
	}
}

func TestDriftSyncerUsesLearnedBiasInCorrectionTarget(t *testing.T) {
	var syncer driftSyncer
	t0 := time.Unix(0, 0)

	got := syncer.observe(9_900, 10_000, 1, true, t0)
	if !got.calibrated || got.baseline != -100 {
		t.Fatalf("unexpected baseline decision: %+v", got)
	}
	got = syncer.observe(10_700, 11_000, 1, true, t0.Add(time.Second))
	if !got.seek || got.targetMs != 10_900 || got.baseline != -100 {
		t.Fatalf("correction did not preserve learned bias: %+v", got)
	}
}

func TestDriftSyncerWaitsForMotionAfterBuffering(t *testing.T) {
	var syncer driftSyncer
	t0 := time.Unix(0, 0)

	if got := syncer.observe(9_900, 10_000, 1, true, t0); !got.calibrated {
		t.Fatalf("initial sample did not establish a baseline: %+v", got)
	}
	syncer.observe(9_900, 11_000, 1, false, t0.Add(time.Second))
	if got := syncer.observe(9_800, 12_000, 1, true, t0.Add(2*time.Second)); got.seek || got.calibrated {
		t.Fatalf("first post-buffer sample produced a decision: %+v", got)
	}
	if got := syncer.observe(10_800, 13_000, 1, true, t0.Add(3*time.Second)); !got.seek || got.targetMs != 12_900 {
		t.Fatalf("stable post-buffer motion did not use the preserved baseline: %+v", got)
	}
}
