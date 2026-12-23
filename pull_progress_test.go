// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func readPull(t *testing.T, sizes map[string]int64, lines ...string) string {
	t.Helper()

	pull := &imagePull{sizes: sizes, layers: map[string]*pullLayer{}}
	if err := pull.read(strings.NewReader(strings.Join(lines, "\n"))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	return pull.describe()
}

func TestImagePull_Progress(t *testing.T) {
	sizes := map[string]int64{"aaa": 500_000_000, "bbb": 1_000_000_000, "ccc": 1_000_000_000}

	const (
		header    = `{"status":"Pulling from team/app","id":"1.2.3"}`
		existing  = `{"status":"Already exists","id":"aaa"}`
		waiting   = `{"status":"Pulling fs layer","id":"ccc"}`
		half      = `{"status":"Downloading","id":"bbb","progressDetail":{"current":500000000,"total":1000000000}}`
		config    = `{"status":"Downloading","id":"fff","progressDetail":{"current":9000,"total":9000}}`
		bComplete = `{"status":"Download complete","id":"bbb"}`
		cComplete = `{"status":"Download complete","id":"ccc"}`
		extract   = `{"status":"Extracting","id":"bbb","progressDetail":{"current":7,"units":"s"}}`
		bPulled   = `{"status":"Pull complete","id":"bbb"}`
		cPulled   = `{"status":"Pull complete","id":"ccc"}`
	)

	tests := map[string]struct {
		sizes map[string]int64
		lines []string
		want  string
	}{
		"nothing yet":         {sizes, []string{header}, ""},
		"percentage":          {sizes, []string{header, existing, waiting, config, half}, "downloaded 25% (0.5 of 2.0 GB)"},
		"finished layer":      {sizes, []string{existing, waiting, half, bComplete}, "downloaded 50% (1.0 of 2.0 GB)"},
		"extracting":          {sizes, []string{existing, bComplete, cComplete, extract, bPulled}, "downloaded, extracted 1 of 2 layers"},
		"pulled":              {sizes, []string{existing, bPulled, cPulled}, "image pulled"},
		"no manifest":         {nil, []string{existing, waiting, half}, "downloaded 500.0 MB, 0 of 2 layers"},
		"manifest of another": {map[string]int64{"zzz": 5}, []string{waiting, half}, "downloaded 500.0 MB, 0 of 2 layers"},
	}

	for title, test := range tests {
		t.Run(title, func(t *testing.T) {
			if got := readPull(t, test.sizes, test.lines...); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestImagePull_ReportsErrorInOutput(t *testing.T) {
	pull := &imagePull{layers: map[string]*pullLayer{}}

	err := pull.read(strings.NewReader(`{"errorDetail":{"message":"unauthorized"},"error":"unauthorized"}`))
	if err == nil || err.Error() != "unauthorized" {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestLayerSizes_UsesNodePlatform(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()

	image, err := random.Image(2048, 3)
	if err != nil {
		t.Fatal(err)
	}

	other, err := random.Image(1024, 1)
	if err != nil {
		t.Fatal(err)
	}

	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: other, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
		mutate.IndexAddendum{Add: image, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
	)

	reference, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/team/app:1.2.3")
	if err != nil {
		t.Fatal(err)
	}

	if err := remote.WriteIndex(reference, index); err != nil {
		t.Fatal(err)
	}

	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}

	// Swarm adds the digest to the image of a task.
	sizes, err := imageVerifier{}.layerSizes(context.Background(), reference.String()+"@"+digest.String(), nodePlatform(testNode("n1", "node1")))
	if err != nil {
		t.Fatal(err)
	}

	layers, err := image.Layers()
	if err != nil {
		t.Fatal(err)
	}

	if len(sizes) != len(layers) {
		t.Fatalf("got %d layers, want %d", len(sizes), len(layers))
	}

	for _, layer := range layers {
		layerDigest, _ := layer.Digest()
		size, _ := layer.Size()

		if sizes[layerDigest.Hex[:12]] != size {
			t.Errorf("layer %s: got size %d, want %d", layerDigest, sizes[layerDigest.Hex[:12]], size)
		}
	}
}

// pullServer imitates Portainer with one service whose task is preparing until ready is set.
func pullServer(t *testing.T, ready *atomic.Bool, pull http.HandlerFunc) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			pull(w, r)
		case strings.HasSuffix(r.URL.Path, "/services"):
			_ = json.NewEncoder(w).Encode([]portainerService{replicatedService("svc1", "mystack_app", 1, "")})
		case strings.HasSuffix(r.URL.Path, "/nodes"):
			_ = json.NewEncoder(w).Encode([]swarmNode{testNode("n1", "node1")})
		case strings.HasSuffix(r.URL.Path, "/registries"):
			_ = json.NewEncoder(w).Encode([]portainerRegistry{{ID: 7, URL: "registry.invalid"}})
		default:
			state := "preparing"
			if ready.Load() {
				state = "running"
			}

			task := testTask("t1", 1, "n1", state, "running")
			task.Spec.ContainerSpec.Image = "registry.invalid/team/app:1.2.3"
			_ = json.NewEncoder(w).Encode([]dockerTask{task})
		}
	}))
}

func TestWaitForStackRunning_FollowsPullOnNode(t *testing.T) {
	var (
		ready atomic.Bool
		pulls atomic.Int32
	)

	srv := pullServer(t, &ready, func(w http.ResponseWriter, r *http.Request) {
		pulls.Add(1)

		if target := r.Header.Get("X-PortainerAgent-Target"); target != "node1" {
			t.Errorf("unexpected target node %q", target)
		}

		if auth, _ := registryAuthHeaderValue(7); r.Header.Get("X-Registry-Auth") != auth {
			t.Errorf("unexpected registry auth %q", r.Header.Get("X-Registry-Auth"))
		}

		if image := r.URL.Query().Get("fromImage"); image != "registry.invalid/team/app:1.2.3" {
			t.Errorf("unexpected image %q", image)
		}

		fmt.Fprintln(w, `{"status":"Pulling fs layer","id":"aaa"}`)
		w.(http.Flusher).Flush()
		time.AfterFunc(100*time.Millisecond, func() { ready.Store(true) })

		// The pull outlives the running check, which must cancel it.
		<-r.Context().Done()
	})
	defer srv.Close()

	c := newTestClient(t, srv.Client(), srv.URL, "prod")
	c.StackName = "mystack"
	c.PullProgress = true

	if err := c.WaitForStackRunning(context.Background(), 1, 30*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if pulls.Load() != 1 {
		t.Errorf("got %d pulls, want 1", pulls.Load())
	}
}

func TestWaitForStackRunning_PullFailureDoesNotFailDeploy(t *testing.T) {
	var ready atomic.Bool

	output := captureLog(t)
	srv := pullServer(t, &ready, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "node not found", http.StatusInternalServerError)
		time.AfterFunc(100*time.Millisecond, func() { ready.Store(true) })
	})
	defer srv.Close()

	c := newTestClient(t, srv.Client(), srv.URL, "prod")
	c.StackName = "mystack"
	c.PullProgress = true

	if err := c.WaitForStackRunning(context.Background(), 1, 30*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if warnings := strings.Count(output.String(), "No pull progress for image"); warnings != 1 {
		t.Errorf("got %d warnings, want 1:\n%s", warnings, output.String())
	}
}
