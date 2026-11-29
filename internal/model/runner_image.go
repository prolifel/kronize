package model

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type RunnerImage struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Image       string    `json:"image"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type CreateRunnerImageRequest struct {
	Name        string `json:"name"`
	Image       string `json:"image"`
	Description string `json:"description"`
}

type UpdateRunnerImageRequest struct {
	Name        *string `json:"name,omitempty"`
	Image       *string `json:"image,omitempty"`
	Description *string `json:"description,omitempty"`
}

var defaultAllowedRegistries = map[string]bool{
	"docker.io":            true,
	"index.docker.io":      true,
	"registry-1.docker.io": true,
	"ghcr.io":              true,
	"quay.io":              true,
	"gcr.io":               true,
	"cr.prolifel.com":      true,
}

// isNumericIPAlias detects decimal (2130706433), short (127.1), octal (0177.0.0.1),
// or hex (0x7f.0.0.1) IPv4 aliases that net.ParseIP does not recognize.
func isNumericIPAlias(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.ParseUint(p, 0, 32); err != nil {
			return false
		}
	}
	return true
}

func allowedRegistrySet() map[string]bool {
	if allowed := strings.TrimSpace(os.Getenv("ALLOWED_RUNNER_REGISTRIES")); allowed != "" {
		set := make(map[string]bool)
		for _, entry := range strings.Split(allowed, ",") {
			h := strings.ToLower(strings.TrimSpace(entry))
			if h != "" {
				set[h] = true
			}
		}
		return set
	}
	set := make(map[string]bool, len(defaultAllowedRegistries)+1)
	for k, v := range defaultAllowedRegistries {
		set[k] = v
	}
	if regURL := strings.TrimSpace(os.Getenv("REGISTRY_URL")); regURL != "" {
		regURL = strings.TrimPrefix(regURL, "https://")
		regURL = strings.TrimPrefix(regURL, "http://")
		if idx := strings.IndexByte(regURL, '/'); idx != -1 {
			regURL = regURL[:idx]
		}
		if h, _, err := net.SplitHostPort(regURL); err == nil {
			regURL = h
		}
		if regURL != "" {
			set[strings.ToLower(regURL)] = true
		}
	}
	return set
}

// ValidateRunnerImageRef validates a Docker image reference and enforces a strict
// registry allow-list while blocking IP literals/aliases, internal hosts, and non-443 ports.
func ValidateRunnerImageRef(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("image reference is required")
	}
	if strings.ContainsAny(ref, " \t\r\n\x00?#") || strings.Contains(ref, "://") {
		return fmt.Errorf("invalid image reference format")
	}

	// Determine if the first path segment specifies a registry host.
	registry := ""
	if idx := strings.IndexByte(ref, '/'); idx != -1 {
		first := ref[:idx]
		if strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost") {
			registry = first
		}
	}

	if registry != "" {
		host := registry
		port := ""
		if strings.HasPrefix(registry, "[") {
			return fmt.Errorf("IP literal registry hosts are forbidden")
		}
		if h, p, err := net.SplitHostPort(registry); err == nil {
			host = h
			port = p
		} else if strings.Contains(registry, ":") {
			return fmt.Errorf("invalid registry host:port")
		}

		if port != "" && port != "443" {
			return fmt.Errorf("non-standard registry port %q is forbidden", port)
		}

		lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
		if lowerHost == "" {
			return fmt.Errorf("empty registry host")
		}
		if net.ParseIP(lowerHost) != nil || isNumericIPAlias(lowerHost) {
			return fmt.Errorf("IP literal registry host %q is forbidden", host)
		}
		if lowerHost == "localhost" ||
			strings.HasSuffix(lowerHost, ".localhost") ||
			strings.HasSuffix(lowerHost, ".local") ||
			strings.HasSuffix(lowerHost, ".internal") {
			return fmt.Errorf("internal/local registry host %q is forbidden", host)
		}

		if !allowedRegistrySet()[lowerHost] {
			return fmt.Errorf("registry %q is not in the allowed runner registries", host)
		}
	}

	return nil
}
