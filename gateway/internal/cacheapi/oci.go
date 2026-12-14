package cacheapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

const (
	maxOCIManifestBytes = 32 << 20
	maxOCIIndexCount    = 128
	maxOCIBlobCount     = 4096
)

type ociDescriptor struct {
	Digest   string `json:"digest"`
	Platform struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        *ociDescriptor  `json:"config,omitempty"`
	Layers        []ociDescriptor `json:"layers,omitempty"`
	Manifests     []ociDescriptor `json:"manifests,omitempty"`
	FSLayers      []struct {
		BlobSum string `json:"blobSum"`
	} `json:"fsLayers,omitempty"`
}

func (h *Handler) prefetchOCI(ctx context.Context, request Request) (Result, error) {
	result := Result{Ecosystem: "oci", Requested: append([]string(nil), request.Packages...)}
	if h.cfg.OCI == nil {
		return result, errors.New("OCI registry cache is disabled")
	}
	accept := make(http.Header)
	accept.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.docker.distribution.manifest.v1+json",
	}, ", "))
	for _, image := range request.Packages {
		repository, reference, err := parseOCIReference(image, h.cfg.OCIConfig.DefaultUpstream)
		if err != nil {
			return result, err
		}
		if err := store.ValidateRepository(repository); err != nil {
			return result, fmt.Errorf("invalid OCI repository %q: %w", repository, err)
		}
		if _, digestErr := digest.Parse(reference); digestErr != nil {
			if tagErr := store.ValidateTag(reference); tagErr != nil {
				return result, fmt.Errorf("invalid OCI tag %q: %w", reference, tagErr)
			}
		}
		queue := []string{reference}
		visitedManifests := make(map[string]bool)
		visitedBlobs := make(map[string]bool)
		for len(queue) > 0 {
			ref := queue[0]
			queue = queue[1:]
			if visitedManifests[ref] {
				continue
			}
			visitedManifests[ref] = true
			if len(visitedManifests) > maxOCIIndexCount {
				return result, fmt.Errorf("OCI image index exceeds %d manifests", maxOCIIndexCount)
			}
			manifestRoute := "/v2/" + repository + "/manifests/" + ref
			body, fetchErr := fetchMetadata(ctx, h.cfg.OCI, manifestRoute, accept, maxOCIManifestBytes)
			if fetchErr != nil {
				return result, fmt.Errorf("resolve OCI manifest %s: %w", image, fetchErr)
			}
			result.ObjectsFetched++
			result.BytesFetched += int64(len(body))
			if !request.includeDependencies() {
				continue
			}
			var manifest ociManifest
			if err := json.Unmarshal(body, &manifest); err != nil {
				return result, fmt.Errorf("decode OCI manifest %s: %w", ref, err)
			}
			if len(manifest.Manifests) > 0 {
				matches := selectOCIDescriptors(manifest.Manifests, request.Platform)
				if len(matches) == 0 {
					return result, fmt.Errorf("OCI image %s has no manifest matching platform %q", image, request.Platform)
				}
				for _, descriptor := range matches {
					if _, err := digest.Parse(descriptor.Digest); err != nil {
						return result, fmt.Errorf("OCI index contains invalid manifest digest %q", descriptor.Digest)
					}
					queue = append(queue, descriptor.Digest)
				}
				continue
			}

			descriptors := make([]ociDescriptor, 0, len(manifest.Layers)+1+len(manifest.FSLayers))
			if manifest.Config != nil {
				descriptors = append(descriptors, *manifest.Config)
			}
			descriptors = append(descriptors, manifest.Layers...)
			for _, layer := range manifest.FSLayers {
				descriptors = append(descriptors, ociDescriptor{Digest: layer.BlobSum})
			}
			if len(descriptors) > maxOCIBlobCount {
				return result, fmt.Errorf("OCI manifest lists more than %d config/layer blobs", maxOCIBlobCount)
			}
			for _, descriptor := range descriptors {
				if _, err := digest.Parse(descriptor.Digest); err != nil {
					return result, fmt.Errorf("OCI manifest contains invalid blob digest %q", descriptor.Digest)
				}
				if visitedBlobs[descriptor.Digest] {
					continue
				}
				visitedBlobs[descriptor.Digest] = true
				if len(visitedBlobs) > maxOCIBlobCount {
					return result, fmt.Errorf("OCI image exceeds %d unique blobs", maxOCIBlobCount)
				}
				blobRoute := "/v2/" + repository + "/blobs/" + descriptor.Digest
				n, blobErr := fetchArtifact(ctx, h.cfg.OCI, blobRoute, nil)
				if blobErr != nil {
					return result, fmt.Errorf("prefetch OCI blob %s: %w", descriptor.Digest, blobErr)
				}
				result.ObjectsFetched++
				result.BytesFetched += n
			}
		}
		result.Resolved = append(result.Resolved, image)
	}
	return result, nil
}

func parseOCIReference(value, defaultUpstream string) (string, string, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, " \t\r\n") {
		return "", "", errors.New("OCI image reference is empty or contains whitespace")
	}
	repository, reference := value, "latest"
	if i := strings.LastIndex(value, "@"); i >= 0 {
		repository, reference = value[:i], value[i+1:]
	} else {
		lastSlash := strings.LastIndex(value, "/")
		if i := strings.LastIndex(value, ":"); i > lastSlash {
			repository, reference = value[:i], value[i+1:]
		}
	}
	if repository == "" || reference == "" {
		return "", "", fmt.Errorf("invalid OCI image reference %q", value)
	}
	_, _, hasPath := strings.Cut(repository, "/")
	if !hasPath && defaultUpstream == "docker.io" {
		repository = "library/" + repository
	}
	return repository, reference, nil
}

func selectOCIDescriptors(descriptors []ociDescriptor, platform string) []ociDescriptor {
	if strings.TrimSpace(platform) == "" {
		return descriptors
	}
	parts := strings.Split(platform, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	var result []ociDescriptor
	for _, descriptor := range descriptors {
		if descriptor.Platform.OS != parts[0] || descriptor.Platform.Architecture != parts[1] {
			continue
		}
		if len(parts) == 3 && descriptor.Platform.Variant != parts[2] {
			continue
		}
		result = append(result, descriptor)
	}
	return result
}
