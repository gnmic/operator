package gnmic

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	gapi "github.com/openconfig/gnmic/pkg/api/types"
)

// buildSubscriptionConfig creates a gNMIc SubscriptionConfig from a Subscription
// TODO: complete the mapping from spec to config
func buildSubscriptionConfig(subNN string, subscription *gnmicv1alpha1.SubscriptionSpec, outputs []string, allSubs map[string]gnmicv1alpha1.SubscriptionSpec) *gapi.SubscriptionConfig {
	mode, streamMode := specModeToConfig(subscription.Mode)

	config := &gapi.SubscriptionConfig{
		Name:              subNN,
		Prefix:            subscription.Prefix,
		Paths:             subscription.Paths,
		Mode:              mode,
		StreamMode:        streamMode,
		UpdatesOnly:       subscription.UpdatesOnly,
		SuppressRedundant: subscription.SuppressRedundant,
		Depth:             subscription.Depth,
		Target:            subscription.Target,
		Outputs:           outputs,
	}

	if subscription.Encoding != "" {
		config.Encoding = &subscription.Encoding
	}
	if subscription.SampleInterval.Duration > 0 {
		config.SampleInterval = &subscription.SampleInterval.Duration
	}
	if subscription.HeartbeatInterval.Duration > 0 {
		config.HeartbeatInterval = &subscription.HeartbeatInterval.Duration
	}
	if subscription.Qos != nil {
		config.Qos = subscription.Qos
	}
	if hasHistory(subscription) {
		config.History = &gapi.HistoryConfig{
			Snapshot: subscription.History.Snapshot.Time,
			Start:    subscription.History.Start.Time,
			End:      subscription.History.End.Time,
		}
	}
	children, _ := streamSubscriptions(subNN, subscription, allSubs)
	if len(children) > 0 && len(subscription.Paths) > 0 {
		// gNMIc takes either paths or stream subscriptions
		children = append([]*gapi.SubscriptionConfig{streamSubscriptionConfig(subNN, subscription, subscription.Paths)}, children...)
		config.Paths = nil
	}
	config.StreamSubscriptions = children
	return config
}

// hasHistory reports whether the subscription asks for historical data.
func hasHistory(spec *gnmicv1alpha1.SubscriptionSpec) bool {
	h := spec.History
	return h != nil && (!h.Snapshot.IsZero() || !h.Start.IsZero() || !h.End.IsZero())
}

// streamSubscriptions resolves spec.streamSubscriptions, and says which of them cannot be
// part of the group and why.
//
// The spec holds bare Subscription names, while allSubs is keyed
// "<namespace>/<pipeline>/<name>" so two pipelines sharing one Subscription CR keep
// separate output bindings.
func streamSubscriptions(subNN string, group *gnmicv1alpha1.SubscriptionSpec, allSubs map[string]gnmicv1alpha1.SubscriptionSpec) ([]*gapi.SubscriptionConfig, []string) {
	var configs []*gapi.SubscriptionConfig
	var problems []string
	for _, name := range group.StreamSubscriptions {
		key := siblingSubscriptionKey(subNN, name)
		child, ok := allSubs[key]
		problem := ""
		var paths []string
		switch {
		case !ok:
			problem = "is not selected by the pipeline"
		case key == subNN:
			problem = "is the group itself"
		case len(child.Paths) == 0:
			problem = "has no paths"
		default:
			if paths, ok = childPaths(group.Prefix, &child); !ok {
				problem = "has a prefix that cannot be combined with the group's prefix or its own paths"
			}
		}
		if problem != "" {
			problems = append(problems, fmt.Sprintf("stream subscription %q %s", name, problem))
			continue
		}
		configs = append(configs, streamSubscriptionConfig(key, &child, paths))
	}
	return configs, problems
}

// streamSubscriptionConfig holds what gNMIc lets the members of a group have. All else,
// such as the encoding, comes from the group; gNMIc refuses a member that sets it.
func streamSubscriptionConfig(name string, spec *gnmicv1alpha1.SubscriptionSpec, paths []string) *gapi.SubscriptionConfig {
	_, streamMode := specModeToConfig(spec.Mode)
	config := &gapi.SubscriptionConfig{
		Name:              name,
		Paths:             paths,
		StreamMode:        streamMode,
		SuppressRedundant: spec.SuppressRedundant,
	}
	if spec.SampleInterval.Duration > 0 {
		config.SampleInterval = &spec.SampleInterval.Duration
	}
	if spec.HeartbeatInterval.Duration > 0 {
		config.HeartbeatInterval = &spec.HeartbeatInterval.Duration
	}
	return config
}

// childPaths returns the paths of a group member. The whole group shares one prefix, so
// a prefix of the member's own becomes part of its paths.
func childPaths(groupPrefix string, child *gnmicv1alpha1.SubscriptionSpec) ([]string, bool) {
	if child.Prefix == "" || child.Prefix == groupPrefix {
		return child.Paths, true
	}
	if groupPrefix != "" {
		return nil, false
	}
	paths := make([]string, 0, len(child.Paths))
	for _, path := range child.Paths {
		// "origin:/a/b" cannot follow a prefix
		if origin, _, _ := strings.Cut(path, "/"); strings.Contains(origin, ":") && !strings.Contains(origin, "[") {
			return nil, false
		}
		joined := strings.TrimSuffix(child.Prefix, "/")
		if path = strings.Trim(path, "/"); path != "" {
			joined += "/" + path
		}
		paths = append(paths, joined)
	}
	return paths, true
}

// checkSubscription reports why gNMIc would refuse the subscription. Some versions then
// refuse the config of the whole cluster, the others only collect nothing for it.
func checkSubscription(config *gapi.SubscriptionConfig) error {
	if len(config.StreamSubscriptions) > 0 && config.Mode != "" && config.Mode != "STREAM" {
		return fmt.Errorf("mode %s cannot have stream subscriptions", config.Mode)
	}
	if len(config.StreamSubscriptions) == 0 && len(config.Paths) == 0 && config.Prefix == "" {
		return errors.New("nothing to subscribe to")
	}
	return nil
}

// usableSubscriptions returns the names of the subscriptions gNMIc can use, sorted.
func usableSubscriptions(data *PipelineData) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(data.Subscriptions)) {
		spec := data.Subscriptions[name]
		if checkSubscription(buildSubscriptionConfig(name, &spec, nil, data.Subscriptions)) == nil {
			names = append(names, name)
		}
	}
	return names
}

// SubscriptionProblems says which subscriptions of a pipeline are left out, and which
// members their groups go without, in a fixed order.
func SubscriptionProblems(data *PipelineData) []string {
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(data.Subscriptions)) {
		spec := data.Subscriptions[name]
		short := name[strings.LastIndex(name, Delimiter)+1:]
		_, members := streamSubscriptions(name, &spec, data.Subscriptions)
		for _, problem := range members {
			problems = append(problems, fmt.Sprintf("subscription %q: %s", short, problem))
		}
		if err := checkSubscription(buildSubscriptionConfig(name, &spec, nil, data.Subscriptions)); err != nil {
			problems = append(problems, fmt.Sprintf("subscription %q is left out: %v", short, err))
		}
	}
	return problems
}

// siblingSubscriptionKey resolves a bare Subscription name against the
// pipeline-scoped key of the Subscription that referenced it.
func siblingSubscriptionKey(subNN, name string) string {
	if i := strings.LastIndex(subNN, Delimiter); i >= 0 {
		return subNN[:i+1] + name
	}
	return name
}

// specModeToConfig splits a mode string like "STREAM/SAMPLE" into mode and stream mode
func specModeToConfig(mode string) (string, string) {
	parts := strings.SplitN(mode, "/", 2)
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], parts[1]
}
