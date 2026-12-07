package ocischema

import (
	"encoding/json"
	"fmt"
	"regexp"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// The repository may already contain payloads from before these fields were
// interpreted. Keep the wire values separate from the rest of the manifest.
type referrerFields struct {
	ArtifactType json.RawMessage `json:"artifactType"`
	Subject      json.RawMessage `json:"subject"`
}

func (f referrerFields) decode() (string, *v1.Descriptor) {
	var artifactType string
	var subject *v1.Descriptor
	if err := json.Unmarshal(f.ArtifactType, &artifactType); err != nil {
		artifactType = ""
	}
	if err := json.Unmarshal(f.Subject, &subject); err != nil {
		subject = nil
	}
	return artifactType, subject
}

// mediaTypeName follows the restricted type and subtype names in RFC 6838 §4.2.
var mediaTypeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]{0,126}/[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]{0,126}$`)

// ValidateReferrerMetadata validates the fields interpreted for new uploads.
func ValidateReferrerMetadata(payload []byte) error {
	var fields referrerFields
	if err := json.Unmarshal(payload, &fields); err != nil {
		return err
	}
	if len(fields.ArtifactType) != 0 {
		var artifactType string
		if err := json.Unmarshal(fields.ArtifactType, &artifactType); err != nil {
			return fmt.Errorf("invalid artifactType: %w", err)
		}
		if artifactType != "" && !mediaTypeName.MatchString(artifactType) {
			return fmt.Errorf("invalid artifactType %q", artifactType)
		}
	}
	if len(fields.Subject) != 0 {
		var subject *v1.Descriptor
		if err := json.Unmarshal(fields.Subject, &subject); err != nil {
			return fmt.Errorf("invalid subject: %w", err)
		}
		if subject != nil {
			if err := subject.Digest.Validate(); err != nil {
				return fmt.Errorf("invalid subject.digest: %w", err)
			}
			if !mediaTypeName.MatchString(subject.MediaType) {
				return fmt.Errorf("invalid subject.mediaType %q", subject.MediaType)
			}
		}
	}
	return nil
}
