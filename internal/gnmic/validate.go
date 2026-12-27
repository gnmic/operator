package gnmic

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// ValidatePipeline reports what in a pipeline's outputs, inputs and processors cannot
// be turned into collector configuration. Build stops at the first such problem, for
// every pipeline of the cluster; checking each pipeline first lets the caller leave
// out only the one that is wrong. The error is the same for the same input.
func ValidatePipeline(data *PipelineData) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(data.Outputs)) {
		spec := data.Outputs[name]
		config, err := buildOutputConfig(&spec, &outputConfigOptions{})
		if err == nil && spec.Type == PrometheusOutputType {
			_, err = prometheusListenPort(config)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("output %q: %w", name, err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(data.Inputs)) {
		spec := data.Inputs[name]
		if _, err := buildInputConfig(&spec, nil, nil); err != nil {
			errs = append(errs, fmt.Errorf("input %q: %w", name, err))
		}
	}
	processors := make(map[string]gnmicv1alpha1.ProcessorSpec)
	maps.Copy(processors, data.OutputProcessors)
	maps.Copy(processors, data.InputProcessors)
	for _, name := range slices.Sorted(maps.Keys(processors)) {
		spec := processors[name]
		if _, err := buildProcessorConfig(&spec); err != nil {
			errs = append(errs, fmt.Errorf("processor %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// prometheusListenPort returns the port a Prometheus output config pins, or 0 when it
// leaves the choice to the operator.
func prometheusListenPort(config map[string]any) (int32, error) {
	raw := config["listen"]
	if raw == nil {
		return 0, nil
	}
	listen, ok := raw.(string)
	if !ok {
		return 0, fmt.Errorf("listen must be a string, got %T", raw)
	}
	return ParseListenPort(listen)
}
