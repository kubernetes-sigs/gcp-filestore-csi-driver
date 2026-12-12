/*
Copyright 2020 The Kubernetes Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/component-base/metrics"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/common"
)

const (
	// envGKEFilestoreCSIVersion is an environment variable set in the Filestore CSI driver controller manifest
	// with the current version of the GKE component.
	envGKEFilestoreCSIVersion = "GKE_FILESTORECSI_VERSION"

	subSystem                   = "filestorecsi"
	operationsLatencyMetricName = "operations_seconds"

	labelStatusCode    = "grpc_status_code"
	labelMethodName    = "method_name"
	labelFilestoreMode = "filestore_mode"

	// NFS lock release metrics.
	kubeAPIDurationMetricName  = "kube_api_duration_seconds"
	lockReleaseCountMetricName = "lock_release_count"
	// volumePoolPublishEvictionCountMetricName counts volume pool volume
	// publishes that replaced the entry of a node that no longer exists in the volume's IP ACLs.
	volumePoolPublishEvictionCountMetricName = "volume_pool_publish_eviction_count"
	// volumePoolUnpublishUnknownNodeCountMetricName counts volume pool volume
	// unpublishes that left the IP ACLs unchanged because the node's address is unknown.
	volumePoolUnpublishUnknownNodeCountMetricName = "volume_pool_unpublish_unknown_node_count"
	// Label op_status_code indicates whether the k8s API operation succeeds or not.
	labelOpStatusCode = "op_status_code"
	successStatusCode = "success"
	failureStatusCode = "failure"
	// Label resource_type indicates the resource that the k8s API is querying.
	labelResourceType     = "resource_type"
	ConfigMapResourceType = "configmap"
	NodeResourceType      = "node"
	// Label op_type indicates the k8s API operation type.
	labelOpType  = "op_type"
	GetOpType    = "get"
	CreateOpType = "create"
	UpdateOpType = "update"
	ListOpType   = "list"
	// Label op_source indicates the CSI operation which initiates the k8s API operation.
	labelOpSource       = "op_source"
	NodeStageOpSource   = "node_stage_volume"
	NodeUnstageOpSource = "node_unstage_volume"
	ReconcilerOpSource  = "lock_release_reconciler"
	// Label status_code indicates whether the lock release rpc call succeeds or not.
	labelLockReleaseStatusCode = "status_code"
)

var (
	metricBuckets        = []float64{.1, .25, .5, 1, 2.5, 5, 10, 15, 30, 60, 120, 300, 600}
	kubeAPIMetricBuckets = []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024}

	// This metric is exposed only from the controller driver component when GKE_FILESTORECSI_VERSION env variable is set.
	gkeComponentVersion = metrics.NewGaugeVec(&metrics.GaugeOpts{
		Name: "component_version",
		Help: "Metric to expose the version of the FILESTORECSI GKE component.",
	}, []string{"component_version"})

	operationSeconds = metrics.NewHistogramVec(
		&metrics.HistogramOpts{
			Subsystem: subSystem,
			Name:      operationsLatencyMetricName,
			Buckets:   metricBuckets,
		},
		[]string{labelStatusCode, labelMethodName, labelFilestoreMode},
	)

	lockReleaseCount = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Subsystem: subSystem,
			Name:      lockReleaseCountMetricName,
			Help:      "Metric to expose count of node driver initiated filestore lock release operations.",
		},
		[]string{labelLockReleaseStatusCode},
	)

	kubeAPIDurationMilliseconds = metrics.NewHistogramVec(
		&metrics.HistogramOpts{
			Subsystem: subSystem,
			Name:      kubeAPIDurationMetricName,
			Buckets:   kubeAPIMetricBuckets,
			Help:      "Metric to expose duration of node driver initiated k8s API operations.",
		},
		[]string{labelOpStatusCode, labelResourceType, labelOpType, labelOpSource},
	)

	volumePoolPublishEvictionCount = metrics.NewCounter(
		&metrics.CounterOpts{
			Subsystem: subSystem,
			Name:      volumePoolPublishEvictionCountMetricName,
			Help:      "Metric to expose count of volume pool volume publishes that replaced the entry of a node that no longer exists in the volume's IP ACLs.",
		},
	)

	volumePoolUnpublishUnknownNodeCount = metrics.NewCounter(
		&metrics.CounterOpts{
			Subsystem: subSystem,
			Name:      volumePoolUnpublishUnknownNodeCountMetricName,
			Help:      "Metric to expose count of volume pool volume unpublishes that left the volume's IP ACLs unchanged because the address of the node is unknown.",
		},
	)
)

type MetricsManager struct {
	registry metrics.KubeRegistry
}

func NewMetricsManager() *MetricsManager {
	mm := &MetricsManager{
		registry: metrics.NewKubeRegistry(),
	}
	metrics.RegisterProcessStartTime(mm.registry.Register)
	return mm
}

func (mm *MetricsManager) GetRegistry() metrics.KubeRegistry {
	return mm.registry
}

func (mm *MetricsManager) RegisterOperationSecondsMetric() {
	mm.registry.MustRegister(operationSeconds)
}

func (mm *MetricsManager) RegisterLockReleaseCountnMetric() {
	mm.registry.MustRegister(lockReleaseCount)
}

func (mm *MetricsManager) RegisterKubeAPIDurationMetric() {
	mm.registry.MustRegister(kubeAPIDurationMilliseconds)
}

func (mm *MetricsManager) RegisterVolumePoolPublishEvictionCountMetric() {
	mm.registry.MustRegister(volumePoolPublishEvictionCount)
}

// RecordVolumePoolPublishEviction counts a volume pool volume publish that
// replaced the entry of a node that no longer exists in the volume's IP ACLs.
func (mm *MetricsManager) RecordVolumePoolPublishEviction() {
	volumePoolPublishEvictionCount.Inc()
}

func (mm *MetricsManager) RegisterVolumePoolUnpublishUnknownNodeCountMetric() {
	mm.registry.MustRegister(volumePoolUnpublishUnknownNodeCount)
}

// RecordVolumePoolUnpublishUnknownNode counts a volume pool volume unpublish
// that left the volume's IP ACLs unchanged because the address of the node is
// unknown, so that any entry of the node stays.
func (mm *MetricsManager) RecordVolumePoolUnpublishUnknownNode() {
	volumePoolUnpublishUnknownNodeCount.Inc()
}

func (mm *MetricsManager) registerComponentVersionMetric() {
	mm.registry.MustRegister(gkeComponentVersion)
}

func (mm *MetricsManager) recordComponentVersionMetric() error {
	v := getEnvVar(envGKEFilestoreCSIVersion)
	if v == "" {
		klog.V(2).Info("Skip emitting component version metric")
		return fmt.Errorf("Failed to register GKE component version metric, env variable %v not defined", envGKEFilestoreCSIVersion)
	}

	klog.Infof("Emit component_version metric with value %v", v)
	gkeComponentVersion.WithLabelValues(v).Set(1.0)
	return nil
}

func (mm *MetricsManager) RecordOperationMetrics(opErr error, methodName string, filestoreMode string, opDuration time.Duration) {
	operationSeconds.WithLabelValues(errorCodeLabelValue(opErr), methodName, filestoreMode).Observe(opDuration.Seconds())
}

func (mm *MetricsManager) RecordKubeAPIMetrics(opErr error, resourceType, opType, opSource string, opDuration time.Duration) {
	var statusCode string
	if opErr == nil {
		statusCode = successStatusCode
	} else {
		statusCode = failureStatusCode
	}
	kubeAPIDurationMilliseconds.WithLabelValues(statusCode, resourceType, opType, opSource).Observe(float64(opDuration.Milliseconds()))
}

func (mm *MetricsManager) RecordLockReleaseMetrics(opErr error) {
	var statusCode string
	if opErr == nil {
		statusCode = successStatusCode
	} else {
		statusCode = failureStatusCode
	}
	lockReleaseCount.WithLabelValues(statusCode).Inc()
}

func getErrorCode(err error) string {
	if err == nil {
		return codes.OK.String()
	}

	st, ok := status.FromError(err)
	if !ok {
		// This is not gRPC error. The operation must have failed before gRPC
		// method was called, otherwise we would get gRPC error.
		return "unknown-non-grpc"
	}

	return st.Code().String()
}

func (mm *MetricsManager) EmitGKEComponentVersion() error {
	mm.registerComponentVersionMetric()
	if err := mm.recordComponentVersionMetric(); err != nil {
		return err
	}

	return nil
}

// errorCodeLabelValue returns the label value for the given operation error.
func errorCodeLabelValue(operationErr error) string {
	err := codes.OK.String()
	if operationErr != nil {
		// If the operationErr is a TemporaryError, unwrap the temporary error before passing it to CodeForError.
		var tempErr *common.TemporaryError
		if errors.As(operationErr, &tempErr) {
			operationErr = tempErr.Unwrap()
		}
		err = getErrorCode(file.StatusError(operationErr))
	}
	return err
}

// Server represents any type that could serve HTTP requests for the metrics
// endpoint.
type Server interface {
	Handle(pattern string, handler http.Handler)
}

// RegisterToServer registers an HTTP handler for this metrics manager to the
// given server at the specified address/path.
func (mm *MetricsManager) registerToServer(s Server, metricsPath string) {
	s.Handle(metricsPath, metrics.HandlerFor(
		mm.GetRegistry(),
		metrics.HandlerOpts{
			ErrorHandling: metrics.ContinueOnError}))
}

// InitializeHttpHandler sets up a server and creates a handler for metrics.
func (mm *MetricsManager) InitializeHttpHandler(address, path string) {
	mux := http.NewServeMux()
	mm.registerToServer(mux, path)
	go func() {
		klog.Infof("Metric server listening at %q", address)
		if err := http.ListenAndServe(address, mux); err != nil {
			klog.Fatalf("Failed to start metric server at specified address (%q) and path (%q): %s", address, path, err.Error())
		}
	}()
}

func getEnvVar(envVarName string) string {
	v, ok := os.LookupEnv(envVarName)
	if !ok {
		klog.Warningf("%q env not set", envVarName)
		return ""
	}
	return v
}

func IsGKEComponentVersionAvailable() bool {
	if getEnvVar(envGKEFilestoreCSIVersion) == "" {
		return false
	}

	return true
}
