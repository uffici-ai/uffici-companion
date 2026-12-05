package gateway_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/requests"
)

// briefSink keeps every brief the manager hands the plugin.
type briefSink struct {
	mu     sync.Mutex
	briefs []requests.Brief
}

func (s *briefSink) SendBrief(_ context.Context, brief requests.Brief) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.briefs = append(s.briefs, brief)
	return nil
}

func (s *briefSink) SendOpener(context.Context, string, []contracts.Entry) error { return nil }

func (s *briefSink) SendCancel(context.Context, string, contracts.CancelReason) error { return nil }

func (s *briefSink) SendFailure(context.Context, string, string, string) error { return nil }

// briefFor rings the rig once and hands the ring to a request manager over the
// gateway host, returning the brief the plugin would read.
func briefFor(t *testing.T, r *rig) requests.Brief {
	t.Helper()
	r.open(t)
	ring := r.ring(t)
	manager := requests.New(r.host, requests.Options{})
	sink := &briefSink{}
	manager.Attach("conn-1", sink, 48000)
	if err := manager.OnRing(context.Background(), ring); err != nil {
		t.Fatalf("OnRing: %v", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.briefs) != 1 {
		t.Fatalf("%d brief(s), want 1", len(sink.briefs))
	}
	return sink.briefs[0]
}

// The platform's feature list, end to end (#3420): what the gateway advertises
// reaches the brief the plugin reads, unknown values included.
func TestAGatewaysFeatureListReachesTheBrief(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.SetPlatformFeatures([]string{"x"}) })
	brief := briefFor(t, r)
	if !slices.Equal(brief.PlatformFeatures, []string{"x"}) {
		t.Fatalf("the brief carried %#v, want [x]", brief.PlatformFeatures)
	}
}

// A gateway that sends no list: the brief carries an empty one, and the agent
// still connects and is briefed.
func TestAGatewayWithNoListBriefsAnEmptyOne(t *testing.T) {
	r := newRig(t)
	brief := briefFor(t, r)
	if brief.PlatformFeatures == nil || len(brief.PlatformFeatures) != 0 {
		t.Fatalf("the brief carried %#v, want an empty list", brief.PlatformFeatures)
	}
}
