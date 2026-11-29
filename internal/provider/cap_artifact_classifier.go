package provider

import "strings"

// ArtifactClassifier is a provider whose mutable paths include artifact files
// (e.g. branch archives), so mutability alone cannot tell artifacts from indexes.
type ArtifactClassifier interface {
	IsArtifact(path string) bool
}

// IsArtifact reports whether path names an artifact file (package, archive,
// blob) rather than index or metadata; without an ArtifactClassifier that is
// any path the provider classifies immutable. A nil provider counts as artifact.
func IsArtifact(p Provider, path string) bool {
	if p == nil {
		return true
	}
	bare, _, _ := strings.Cut(path, "?")
	if ac, ok := p.(ArtifactClassifier); ok {
		return ac.IsArtifact(bare)
	}
	return p.Classify(bare) == Immutable
}
