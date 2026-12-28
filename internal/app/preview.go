package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// PreviewResult is what a pairing code's preview found, for setup's choice of
// home (#3426).
type PreviewResult int

const (
	// PreviewNamed named the code's agent.
	PreviewNamed PreviewResult = iota
	// PreviewGone is a code the platform no longer knows.
	PreviewGone
	// PreviewOlderGateway is a gateway that has no preview route.
	PreviewOlderGateway
	// PreviewFailed is any other failure; the instruction says what.
	PreviewFailed
)

// PreviewPairing asks the agents gateway which agent a portal-issued code is
// for, spending nothing. The code is secret-class: it travels in the body only.
func PreviewPairing(ctx context.Context, config Config, code string) (protocol.PairingPreviewResponse, PreviewResult, string) {
	pairer, err := previewPairer(config, "")
	if err != nil {
		return protocol.PairingPreviewResponse{}, PreviewFailed, err.Error()
	}
	answer, err := pairer.Preview(ctx, code)
	if err == nil {
		return answer, PreviewNamed, ""
	}
	var classified *gateway.Error
	if errors.As(err, &classified) {
		switch {
		case classified.Class == "not_found":
			return answer, PreviewGone, ""
		// A gateway from before the preview answers an unknown path with a bare
		// 404 that is not its error envelope.
		case classified.Status == http.StatusNotFound && (classified.Class == gateway.ClassEdgeChallenge || classified.Class == gateway.ClassPlatformError):
			return answer, PreviewOlderGateway, ""
		}
		return answer, PreviewFailed, classified.Class
	}
	return answer, PreviewFailed, "unreachable"
}

// IdentifyHome names the agent whose key a home holds, by one connection ticket
// minted with that key and never used; false when the home holds no usable key
// or the gateway refused it. The key never leaves this function but in the
// Authorization header.
func IdentifyHome(ctx context.Context, config Config, home string) (agentID, slug, organizationID string, ok bool) {
	key, err := LoadAgentKey(home, "")
	if err != nil {
		return "", "", "", false
	}
	instanceID := ""
	if raw, readErr := os.ReadFile(filepath.Join(home, InstanceIDFile)); readErr == nil { //nolint:gosec // a companion home
		instanceID = strings.TrimSpace(string(raw))
	}
	pairer, err := previewPairer(config, instanceID)
	if err != nil {
		return "", "", "", false
	}
	answer, err := pairer.Identify(ctx, key, config.Version)
	if err != nil {
		return "", "", "", false
	}
	return answer.AgentID, answer.AgentSlug, answer.OrganizationID, true
}

func previewPairer(config Config, instanceID string) (*gateway.Pairer, error) {
	httpClient, err := HTTPClient(config.CAFile)
	if err != nil {
		return nil, err
	}
	return gateway.NewPairer(gateway.PairerOptions{
		BaseURL: config.GatewayURL, InstanceID: instanceID, Version: config.Version, HTTPClient: httpClient,
	})
}
