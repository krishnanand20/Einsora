package service

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

const maxGPUsPerWorkload = 8

// CreateWorkloadInput is the POST /v1/workloads body.
type CreateWorkloadInput struct {
	Name         string              `json:"name"`
	Kind         domain.WorkloadKind `json:"kind"`
	ImageID      string              `json:"image_id"`
	GPUClass     string              `json:"gpu_class"`
	GPUCount     int                 `json:"gpu_count"`
	SSHPublicKey string              `json:"ssh_public_key,omitempty"` // vm only
	ModelURI     string              `json:"model_uri,omitempty"`      // endpoint only
	// Region is where it runs and its data stays (ADR-0009); empty means the catalog's default.
	Region domain.Region `json:"region,omitempty"`
	// Fallback lists other classes the user accepts, in order, when gpu_class has no room (ADR-0010,
	// ADR-0037): CPU classes among them. Empty means wait for gpu_class. Never used without asking.
	Fallback []string `json:"fallback,omitempty"`
	// FallbackAfter is how long to wait for gpu_class before trying Fallback, as a duration such as
	// "10m"; empty means at once.
	FallbackAfter string `json:"fallback_after,omitempty"`
	// Replicas is how many copies an endpoint runs, itself included (ADR-0038): 1 to
	// domain.MaxReplicas, and 0 means 1. Other kinds run one.
	Replicas int `json:"replicas,omitempty"`
}

func invalid(format string, args ...any) error {
	return domain.Errorf(domain.CodeInvalid, format, args...)
}

func (in CreateWorkloadInput) validate() error {
	switch {
	case !domain.ValidSlug(in.Name):
		return invalid("name must be 1-40 lowercase letters, digits, or '-', starting and ending with a letter or digit")
	case !in.Kind.Valid():
		return invalid("kind must be vm, notebook, or endpoint")
	case in.GPUCount < 1 || in.GPUCount > maxGPUsPerWorkload:
		return invalid("gpu_count must be between 1 and %d", maxGPUsPerWorkload)
	case in.Replicas < 0 || in.Replicas > domain.MaxReplicas:
		return invalid("replicas must be between 1 and %d", domain.MaxReplicas)
	case in.Replicas > 1 && in.Kind != domain.KindEndpoint:
		return invalid("replicas is only valid for model endpoints")
	}
	if _, err := in.fallbackAfter(); err != nil {
		return err
	}
	if len(in.Fallback) > domain.MaxFallbacks {
		return invalid("fallback lists at most %d classes", domain.MaxFallbacks)
	}
	for i, class := range in.Fallback {
		switch {
		case class == "":
			return invalid("fallback classes can't be empty")
		case class == in.GPUClass:
			return invalid("fallback %q is the gpu_class it asks for; list other classes", class)
		case slices.Contains(in.Fallback[:i], class):
			return invalid("fallback %q is listed twice", class)
		}
	}
	switch in.Kind {
	case domain.KindVM:
		if in.ModelURI != "" {
			return invalid("model_uri is only valid for endpoints")
		}
		if !validSSHKey(in.SSHPublicKey) {
			return invalid("ssh_public_key must be a single OpenSSH public key line (ssh-ed25519, ssh-rsa, or ecdsa)")
		}
	case domain.KindEndpoint:
		if in.SSHPublicKey != "" {
			return invalid("ssh_public_key is only valid for VMs")
		}
		if !validModelURI(in.ModelURI) {
			return invalid("model_uri must be an s3:// or hf:// URI with no credentials in it")
		}
	case domain.KindNotebook:
		if in.SSHPublicKey != "" || in.ModelURI != "" {
			return invalid("notebooks take neither ssh_public_key nor model_uri")
		}
	}
	return nil
}

// fallbackAfter parses FallbackAfter: whole seconds (the store keeps seconds), from 0 to
// domain.MaxFallbackAfter, and only with fallbacks to wait for.
func (in CreateWorkloadInput) fallbackAfter() (time.Duration, error) {
	if in.FallbackAfter == "" {
		return 0, nil
	}
	if len(in.Fallback) == 0 {
		return 0, invalid("fallback_after needs at least one fallback class")
	}
	d, err := time.ParseDuration(in.FallbackAfter)
	if err != nil || d%time.Second != 0 {
		return 0, invalid("fallback_after must be a whole number of seconds, minutes, or hours, such as 90s, 10m, or 1h")
	}
	if d < 0 || d > domain.MaxFallbackAfter {
		return 0, invalid("fallback_after must be between 0s and %gh", domain.MaxFallbackAfter.Hours())
	}
	return d, nil
}

func (in CreateWorkloadInput) params() map[string]string {
	p := map[string]string{}
	if in.SSHPublicKey != "" {
		p[domain.ParamSSHPublicKey] = in.SSHPublicKey
	}
	if in.ModelURI != "" {
		p[domain.ParamModelURI] = in.ModelURI
	}
	return p
}

var sshKeyTypes = []string{
	"ssh-ed25519 ", "sk-ssh-ed25519@openssh.com ", "ssh-rsa ",
	"ecdsa-sha2-nistp256 ", "ecdsa-sha2-nistp384 ", "ecdsa-sha2-nistp521 ",
}

// validSSHKey accepts exactly one key line. Rejecting control characters keeps the key
// from smuggling extra directives into cloud-init.
func validSSHKey(k string) bool {
	if len(k) > 4096 || strings.IndexFunc(k, unicode.IsControl) >= 0 {
		return false
	}
	for _, prefix := range sshKeyTypes {
		if strings.HasPrefix(k, prefix) && len(k) > len(prefix)+16 {
			return true
		}
	}
	return false
}

// modelHost is an S3 bucket or Hugging Face organization: no port, no credentials.
var modelHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validModelURI accepts a well-formed s3:// or hf:// URI. Anything that could carry credentials
// (an @ anywhere, or a port, which is how url.Parse reads "user:1234/rest-of-password@") is
// refused: credentials would be copied into the runtime and every log that echoes the URI.
func validModelURI(u string) bool {
	if len(u) > 1024 || strings.ContainsRune(u, '@') ||
		strings.IndexFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.User != nil || !modelHost.MatchString(parsed.Host) {
		return false
	}
	for _, scheme := range []string{"s3://", "hf://"} {
		if rest, ok := strings.CutPrefix(u, scheme); ok && rest != "" && !strings.Contains(rest, "..") {
			return true
		}
	}
	return false
}
