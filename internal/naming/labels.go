package naming

// Labels the operator puts on the objects it owns.
//
// test/integration/harness/names.go mirrors these so suites stay black-box;
// change both.
const (
	LabelClusterName  = "operator.gnmic.dev/cluster"
	LabelOutputName   = "operator.gnmic.dev/output"
	LabelPipelineName = "operator.gnmic.dev/pipeline"
	LabelPodName      = "operator.gnmic.dev/pod-name"

	LabelValueName      = "gnmic"
	LabelValueManagedBy = "gnmic-operator"

	LabelServiceType                      = "operator.gnmic.dev/service-type"
	LabelValueServiceTypeTunnel           = "tunnel"
	LabelValueServiceTypePrometheusOutput = "prometheus-output"
	LabelValueServiceTypeHeadless         = "rest-api"

	LabelOutputType                = "operator.gnmic.dev/output-type"
	LabelValueOutputTypePrometheus = "prometheus-output"

	LabelCertType            = "operator.gnmic.dev/cert-type"
	LabelValueCertTypeClient = "client"
	LabelValueCertTypeTunnel = "tunnel"
	LabelValueCertTypeAPI    = "api"

	// AnnotationBootstrapConfig is a checksum of the collector bootstrap file.
	// The file is mounted with a subPath, which Kubernetes does not refresh, so
	// a change to this annotation is what rolls the pods onto the new file.
	// On a StatefulSet from release 0.6.0 or older it is on the object instead of
	// the pod template, until the config changes.
	AnnotationBootstrapConfig = "operator.gnmic.dev/bootstrap-config"
)
