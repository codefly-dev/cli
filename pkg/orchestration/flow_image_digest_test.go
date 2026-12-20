package orchestration

import (
	"strings"
	"testing"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// digestManager is a stand-in IManager that only reports a unique, a builder
// image digest and its image evidence — the methods OriginImageDigest and
// OriginImageEvidence touch.
type digestManager struct {
	IManager
	unique   string
	digest   string
	image    string
	evidence []*builderv1.ImageSBOM
}

func (m *digestManager) pushedImageReference() string { return m.image }
func (m *digestManager) Unique() string               { return m.unique }
func (m *digestManager) BuilderImageDigest() string   { return m.digest }

func (m *digestManager) BuilderImageEvidence() []*builderv1.ImageSBOM { return m.evidence }

func TestOriginImageDigestReturnsOriginBuildersDigest(t *testing.T) {
	service := &resources.Service{Name: "frontend"}
	service.WithModule("web")
	origin := resources.WithUnique(service).Unique()
	digest := "sha256:" + strings.Repeat("a", 64)

	// A build with dependencies pushes several images; the returned digest must
	// be the origin service's, not a dependency's.
	flow := &Flow{
		originService: service,
		hub: &Hub{managers: []IManager{
			&digestManager{unique: "web/api", digest: "sha256:" + strings.Repeat("b", 64)},
			&digestManager{unique: origin, digest: digest},
		}},
	}

	require.Equal(t, digest, flow.OriginImageDigest())
}

func TestOriginImageDigestEmptyWhenNothingPushed(t *testing.T) {
	service := &resources.Service{Name: "frontend"}
	service.WithModule("web")
	flow := &Flow{
		originService: service,
		hub:           &Hub{managers: []IManager{&digestManager{unique: resources.WithUnique(service).Unique()}}},
	}
	require.Equal(t, "", flow.OriginImageDigest())
}

func TestOriginImageDigestNilHubIsEmpty(t *testing.T) {
	require.Equal(t, "", (&Flow{}).OriginImageDigest())
}

func TestOriginImageEvidenceReturnsOriginBuildersEvidence(t *testing.T) {
	service := &resources.Service{Name: "frontend"}
	service.WithModule("web")
	origin := resources.WithUnique(service).Unique()
	evidence := []*builderv1.ImageSBOM{{Digest: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}}

	// Dependencies are built and scanned too; the caller's subject is the origin.
	flow := &Flow{
		originService: service,
		hub: &Hub{managers: []IManager{
			&digestManager{unique: "web/api", evidence: []*builderv1.ImageSBOM{{Digest: "sha256:" + strings.Repeat("b", 64)}}},
			&digestManager{unique: origin, evidence: evidence},
		}},
	}

	require.Equal(t, evidence, flow.OriginImageEvidence())
}

func TestOriginImageEvidenceNilWhenNothingCollected(t *testing.T) {
	service := &resources.Service{Name: "frontend"}
	service.WithModule("web")
	flow := &Flow{
		originService: service,
		hub:           &Hub{managers: []IManager{&digestManager{unique: resources.WithUnique(service).Unique()}}},
	}
	require.Nil(t, flow.OriginImageEvidence())
}

func TestOriginImageEvidenceNilHubIsEmpty(t *testing.T) {
	require.Nil(t, (&Flow{}).OriginImageEvidence())
}

func TestOriginPushedImage(t *testing.T) {
	service := &resources.Service{Name: "web"}
	service.WithModule("preview")
	digest := "sha256:" + strings.Repeat("a", 64)
	origin := &digestManager{unique: resources.WithUnique(service).Unique(), image: "registry/prefix/preview/web:qualified", digest: digest}
	flow := &Flow{originService: service, hub: &Hub{managers: []IManager{
		&digestManager{unique: "preview/dep", image: "registry/dep:v1", digest: "sha256:" + strings.Repeat("b", 64)}, origin,
	}}}
	got, err := flow.OriginPushedImage()
	require.NoError(t, err)
	require.Equal(t, PushedImage{Image: origin.image, Digest: digest}, got)
	for _, invalid := range []string{"", "sha256:123", "log " + digest} {
		origin.digest = invalid
		_, err = flow.OriginPushedImage()
		require.Error(t, err)
	}
	origin.digest, origin.image = digest, ""
	_, err = flow.OriginPushedImage()
	require.Error(t, err)
}

func TestCachedPushReportsTheVerifiedReference(t *testing.T) {
	b := &Builder{}
	entry := &imageCacheEntry{Pushed: true, Image: "registry.example/preview/web:qualified", Digest: "sha256:" + strings.Repeat("a", 64)}
	b.adoptCachedImage(&builderv1.DockerBuildRecipe{Image: "mirror/preview/web:latest"}, entry, true, false)
	require.Equal(t, entry.Image, b.pushedImage)
	require.Equal(t, entry.Digest, b.ImageDigest())
}
