package room

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/auth"
	"github.com/youwenqwq/yuzu-jukebox/internal/cache"
	"github.com/youwenqwq/yuzu-jukebox/internal/provider"
	"github.com/youwenqwq/yuzu-jukebox/internal/store"
)

type prefetchTestProvider struct {
	playableTestProvider
	baseURL string
}

func (*prefetchTestProvider) ID() string { return "prefetch" }
func (p *prefetchTestProvider) Resolve(_ context.Context, ref provider.TrackRef) (provider.StreamLocator, error) {
	_, id, _ := ref.Split()
	return provider.StreamLocator{URL: p.baseURL + "/" + id, Format: "mp3"}, nil
}

func TestQueuePrefetch(t *testing.T) {
	for _, scenario := range []string{"batch", "append", "restart"} {
		t.Run(scenario, func(t *testing.T) {
			var downloads atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloads.Add(1)
				_, _ = io.WriteString(w, "audio:"+r.URL.Path)
			}))
			defer upstream.Close()
			root := t.TempDir()
			st, err := store.Open(filepath.Join(root, "test.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			reg := provider.NewRegistry()
			reg.Register(&playableTestProvider{})
			reg.Register(&prefetchTestProvider{baseURL: upstream.URL})
			c := cache.New(filepath.Join(root, "cache"), 1<<20, 0, st, reg)
			if scenario == "restart" {
				if err := st.ReplaceQueue(context.Background(), "r1", "current", []store.QueueRow{
					{EntryID: "current", TrackRef: "prefetch:current", DurationMs: 600000},
					{EntryID: "next", TrackRef: "prefetch:next", DurationMs: 600000},
				}); err != nil {
					t.Fatal(err)
				}
			}
			r := New("r1", "room", "", "", st, auth.NewManager("pw", st), c, reg)
			ctx, cancel := context.WithCancel(context.Background())
			go r.Run(ctx)
			defer func() { cancel(); <-r.done }()
			if scenario == "batch" {
				err = r.AddBatchFor(guest, []QueueEntry{
					mkEntry("local:current", guest.ID),
					mkEntry("prefetch:next", guest.ID),
					mkEntry("prefetch:later", guest.ID),
				})
			} else if scenario == "append" {
				if err := r.AddFor(guest, mkEntry("local:current", guest.ID)); err != nil {
					t.Fatal(err)
				}
				err = r.AddFor(guest, mkEntry("prefetch:next", guest.ID))
			}
			if err != nil {
				t.Fatal(err)
			}
			waitCached := func(ref string) {
				t.Helper()
				deadline := time.Now().Add(3 * time.Second)
				for c.Lookup(ctx, provider.TrackRef(ref)) == "" {
					if time.Now().After(deadline) {
						t.Fatalf("%s was not downloaded before playback", ref)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			waitCached("prefetch:next")
			if scenario == "restart" {
				waitCached("prefetch:current")
			}
			snap, err := r.Snapshot(guest)
			if err != nil || snap.Playback.Current == nil || snap.Playback.Current.TrackRef == "prefetch:next" {
				t.Fatalf("prefetch changed playback: snapshot=%+v, err=%v", snap, err)
			}
			before := downloads.Load()
			rc, err := c.OpenStream(ctx, "prefetch:next")
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || string(data) != "audio:/next" || downloads.Load() != before {
				t.Fatalf("playback did not reuse prefetched audio: data=%q, err=%v, downloads=%d -> %d", data, err, before, downloads.Load())
			}
			if scenario == "batch" {
				if c.Lookup(ctx, "prefetch:later") != "" {
					t.Fatal("downloaded beyond the next queued track")
				}
				if err := r.Skip(); err != nil {
					t.Fatal(err)
				}
				waitCached("prefetch:later")
			}
		})
	}
}
