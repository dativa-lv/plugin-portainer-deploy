// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/rs/zerolog/log"
)

const (
	manifestTimeout = 15 * time.Second

	// layerIDLength is the length of the shortened layer digests in Docker's pull output.
	layerIDLength = 12
)

// pullFollower shows download progress of images that Swarm is pulling. Swarm does not report it, so the
// follower pulls the same image on the same node: Docker joins both pulls and reports progress to the second.
type pullFollower struct {
	client     *Client
	endpointID int
	httpClient *http.Client
	registries []portainerRegistry
	pulls      map[pullKey]*imagePull
	running    sync.WaitGroup
}

type pullKey struct {
	nodeID string
	image  string
}

// imagePull is the state of one image pull on one node.
type imagePull struct {
	mu     sync.Mutex
	sizes  map[string]int64 // compressed layer sizes by layer ID; nil when the manifest is not available
	layers map[string]*pullLayer
}

type pullLayer struct {
	existing   bool
	downloaded bool
	extracted  bool
	current    int64
	total      int64
}

// pullMessage is one line of Docker's image pull output.
type pullMessage struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Error    string `json:"error"`
	Progress struct {
		Current int64  `json:"current"`
		Total   int64  `json:"total"`
		Units   string `json:"units"`
	} `json:"progressDetail"`
}

func newPullFollower(client *Client, endpointID int) *pullFollower {
	return &pullFollower{
		client:     client,
		endpointID: endpointID,
		// No timeout: the response lasts as long as the pull.
		httpClient: &http.Client{Transport: client.httpClient.Transport},
		pulls:      map[pullKey]*imagePull{},
	}
}

func (f *pullFollower) wait() {
	f.running.Wait()
}

// follow starts following the pull of an image on a node, unless it already does, and returns its progress.
func (f *pullFollower) follow(ctx context.Context, node swarmNode, image string) string {
	key := pullKey{nodeID: node.ID, image: image}

	if pull, found := f.pulls[key]; found {
		return pull.describe()
	}

	if len(f.pulls) == 0 {
		f.loadRegistries(ctx)
	}

	pull := &imagePull{layers: map[string]*pullLayer{}}
	f.pulls[key] = pull

	f.running.Go(func() {
		pull.setSizes(f.layerSizes(ctx, node, image))

		err := f.stream(ctx, node, image, pull)
		if err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msgf("No pull progress for image %s on node %s", image, node.Description.Hostname)
		}
	})

	return ""
}

func (f *pullFollower) loadRegistries(ctx context.Context) {
	registries, err := f.client.getRegistries(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list Portainer registries; following image pulls without registry credentials")
	}

	f.registries = registries
}

// layerSizes reads the layer sizes from the image manifest, or returns nil when that is not possible.
func (f *pullFollower) layerSizes(ctx context.Context, node swarmNode, image string) map[string]int64 {
	ctx, cancel := context.WithTimeout(ctx, manifestTimeout)
	defer cancel()

	sizes, err := f.client.registry.layerSizes(ctx, image, nodePlatform(node))
	if err != nil {
		log.Debug().Err(err).Msgf("Image size of %s is not available; showing progress without a percentage", image)

		return nil
	}

	return sizes
}

// stream pulls the image on the node and applies Docker's output to pull until the pull ends.
func (f *pullFollower) stream(ctx context.Context, node swarmNode, image string, pull *imagePull) error {
	requestURL := f.client.dockerURL(f.endpointID, "/images/create?fromImage="+url.QueryEscape(image))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, nil)
	if err != nil {
		return fmt.Errorf(requestError+"%w", err)
	}

	req.Header.Set(apiKeyHeader, f.client.APIKey)
	req.Header.Set("X-PortainerAgent-Target", node.Description.Hostname)

	if registryID := registryIDForImage(image, f.registries); registryID != 0 {
		auth, err := registryAuthHeaderValue(registryID)
		if err != nil {
			return err
		}

		req.Header.Set("X-Registry-Auth", auth)
	}

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf(requestFailed+"%w", err)
	}

	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)

		return &statusError{StatusCode: resp.StatusCode, Body: string(body)}
	}

	return pull.read(resp.Body)
}

// read applies Docker's pull output until it ends. Docker reports pull errors in the output, not as an HTTP status.
func (p *imagePull) read(output io.Reader) error {
	decoder := json.NewDecoder(output)

	for {
		var message pullMessage

		err := decoder.Decode(&message)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf(decodeError+"%w", err)
		}

		if message.Error != "" {
			return errors.New(message.Error)
		}

		p.apply(message)
	}
}

func (p *imagePull) setSizes(sizes map[string]int64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.sizes = sizes
}

func (p *imagePull) apply(message pullMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch message.Status {
	case "Pulling fs layer", "Waiting":
		p.layer(message.ID)
	case "Already exists":
		p.layer(message.ID).existing = true
	case "Downloading":
		// Docker reports some progress in seconds instead of bytes.
		if message.Progress.Units == "" {
			layer := p.layer(message.ID)
			layer.current = message.Progress.Current
			layer.total = message.Progress.Total
		}
	case "Verifying Checksum", "Download complete", "Extracting":
		p.layer(message.ID).downloaded = true
	case "Pull complete":
		layer := p.layer(message.ID)
		layer.downloaded = true
		layer.extracted = true
	}
}

func (p *imagePull) layer(id string) *pullLayer {
	if p.layers[id] == nil {
		p.layers[id] = &pullLayer{}
	}

	return p.layers[id]
}

// pullTotals sums up the layers that the node did not have yet.
type pullTotals struct {
	layers     int
	downloaded int
	extracted  int
	bytes      int64
	size       int64
}

func (t *pullTotals) add(layer *pullLayer, size int64) {
	t.layers++
	t.size += size

	switch {
	case layer == nil:
		return
	case layer.downloaded:
		t.downloaded++
		t.bytes += size
	default:
		t.bytes += min(layer.current, size)
	}

	if layer.extracted {
		t.extracted++
	}
}

// describe returns the progress, or an empty string when nothing is known yet.
func (p *imagePull) describe() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.layers) == 0 {
		return ""
	}

	totals, sizeKnown := p.totals()

	switch {
	case totals.layers == totals.extracted:
		return "image pulled"
	case totals.layers == totals.downloaded:
		return fmt.Sprintf("downloaded, extracted %d of %d layers", totals.extracted, totals.layers)
	case sizeKnown:
		return fmt.Sprintf("downloaded %d%% (%s)", totals.bytes*100/totals.size, formatProgress(totals.bytes, totals.size))
	default:
		return fmt.Sprintf("downloaded %s, %d of %d layers", formatBytes(totals.bytes), totals.downloaded, totals.layers)
	}
}

// totals uses the manifest when it describes the pulled layers, and otherwise only what Docker reported so far.
func (p *imagePull) totals() (pullTotals, bool) {
	var fromManifest, fromOutput pullTotals

	for id, size := range p.sizes {
		layer := p.layers[id]
		if layer != nil && layer.existing {
			continue
		}

		fromManifest.add(layer, size)
	}

	matched := false

	for id, layer := range p.layers {
		if _, known := p.sizes[id]; known {
			matched = true
		}

		if !layer.existing {
			fromOutput.add(layer, max(layer.current, layer.total))
		}
	}

	if matched {
		return fromManifest, fromManifest.size > 0
	}

	return fromOutput, false
}

// layerSizes returns the compressed size of each layer of the image for a platform, by layer ID.
func (v imageVerifier) layerSizes(ctx context.Context, image string, platform v1.Platform) (map[string]int64, error) {
	reference, err := name.ParseReference(image)
	if err != nil {
		return nil, err
	}

	options := append(v.remoteOptions(ctx, reference), remote.WithPlatform(platform))

	remoteImage, err := remote.Image(reference, options...)
	if err != nil {
		return nil, err
	}

	manifest, err := remoteImage.Manifest()
	if err != nil {
		return nil, err
	}

	sizes := make(map[string]int64, len(manifest.Layers))

	for _, layer := range manifest.Layers {
		id := layer.Digest.Hex
		sizes[id[:min(layerIDLength, len(id))]] = layer.Size
	}

	return sizes, nil
}

// nodePlatform translates the kernel's architecture name, which Swarm reports, to the one used by images.
func nodePlatform(node swarmNode) v1.Platform {
	platform := node.Description.Platform
	architecture := platform.Architecture

	switch architecture {
	case "x86_64":
		architecture = "amd64"
	case "aarch64":
		architecture = "arm64"
	}

	return v1.Platform{
		OS:           strings.ToLower(platform.OS),
		Architecture: architecture,
	}
}

const (
	megabyte = 1000 * 1000
	gigabyte = 1000 * megabyte
)

func formatProgress(done, total int64) string {
	unit, unitName := byteUnit(total)

	return fmt.Sprintf("%.1f of %.1f %s", float64(done)/unit, float64(total)/unit, unitName)
}

func formatBytes(size int64) string {
	unit, unitName := byteUnit(size)

	return fmt.Sprintf("%.1f %s", float64(size)/unit, unitName)
}

func byteUnit(size int64) (float64, string) {
	if size >= gigabyte {
		return gigabyte, "GB"
	}

	return megabyte, "MB"
}
