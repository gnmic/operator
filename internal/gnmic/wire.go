package gnmic

import (
	"encoding/json"
	"time"

	gapi "github.com/openconfig/gnmic/pkg/api/types"
)

// gapi.ClientKeepalive has no JSON names, so it marshals to ones gNMIc does not know: up
// to 0.50.0 gNMIc ignores permit-without-stream, later versions refuse the whole config.
type wireKeepalive struct {
	Time                time.Duration `json:"time,omitempty"`
	Timeout             time.Duration `json:"timeout,omitempty"`
	PermitWithoutStream bool          `json:"permit-without-stream,omitempty"`
}

// wireTarget is a target the way gNMIc reads it. Its own field hides the embedded one.
type wireTarget struct {
	*gapi.TargetConfig
	GRPCKeepalive *wireKeepalive `json:"grpc-keepalive,omitempty"`
}

func newWireTarget(config *gapi.TargetConfig) *wireTarget {
	if config == nil {
		return nil
	}
	return &wireTarget{TargetConfig: config, GRPCKeepalive: (*wireKeepalive)(config.GRPCKeepalive)}
}

// MarshalJSON writes the plan with the names gNMIc knows.
func (p ApplyPlan) MarshalJSON() ([]byte, error) {
	type plain ApplyPlan
	targets := make(map[string]*wireTarget, len(p.Targets))
	for name, config := range p.Targets {
		targets[name] = newWireTarget(config)
	}
	return json.Marshal(struct {
		plain
		Targets map[string]*wireTarget `json:"targets,omitempty"`
	}{plain(p), targets})
}

// MarshalJSON writes the match with the names gNMIc knows.
func (m TunnelTargetMatch) MarshalJSON() ([]byte, error) {
	type plain TunnelTargetMatch
	return json.Marshal(struct {
		plain
		Config *wireTarget `json:"config,omitempty"`
	}{plain(m), newWireTarget(m.Config)})
}
