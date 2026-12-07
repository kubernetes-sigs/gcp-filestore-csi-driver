/*
Copyright 2018 The Kubernetes Authors.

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

package driver

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/leaderelection"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	mount "k8s.io/mount-utils"
	clientset "sigs.k8s.io/gcp-filestore-csi-driver/pkg/client/clientset/versioned"
	sharescheme "sigs.k8s.io/gcp-filestore-csi-driver/pkg/client/clientset/versioned/scheme"
	fsInformers "sigs.k8s.io/gcp-filestore-csi-driver/pkg/client/informers/externalversions"
	listers "sigs.k8s.io/gcp-filestore-csi-driver/pkg/client/listers/multishare/v1"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	metadataservice "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/metadata"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
	lockrelease "sigs.k8s.io/gcp-filestore-csi-driver/pkg/releaselock"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

const (
	// The maximum retry duration = initial duration * retry factor ^ # steps. Rearranging, this gives
	// # steps = log(maximum retry / initial duration) / log(retry factor).
	crdCheckRetryFactor       = 1.5
	crdCheckInitialDurationMs = 100
)

type GCFSDriverConfig struct {
	Name              string          // Driver name
	Version           string          // Driver version
	NodeName          string          // Node name
	RunController     bool            // Run CSI controller service
	RunNode           bool            // Run CSI node service
	Mounter           mount.Interface // Mount library
	Cloud             *cloud.Cloud    // Cloud provider
	MetadataService   metadataservice.Service
	EnableMultishare  bool
	Reconciler        *MultishareReconciler
	Metrics           *metrics.MetricsManager
	EcfsDescription   string
	IsRegional        bool
	ClusterName       string
	FeatureOptions    *GCFSDriverFeatureOptions
	ExtraVolumeLabels map[string]string
	TagManager        cloud.TagService
	// ControllerServer optionally overrides the default single-tenant CSI
	// ControllerServer (for example, with a multi-tenant router).
	ControllerServer csi.ControllerServer
	// ShutdownHook optionally registers a cleanup callback invoked when Run
	// handles SIGINT or SIGTERM, before stopping the gRPC server.
	ShutdownHook            func()
	PSCEndpointCreationMode string
}

type GCFSDriver struct {
	config *GCFSDriverConfig

	// CSI RPC servers
	ids csi.IdentityServer
	ns  csi.NodeServer
	cs  csi.ControllerServer

	// Stateful CSI driver
	recon         *MultishareReconciler
	factory       fsInformers.SharedInformerFactory
	coreFactory   informers.SharedInformerFactory
	driverFactory fsInformers.SharedInformerFactory

	// Plugin capabilities
	vcap  map[csi.VolumeCapability_AccessMode_Mode]*csi.VolumeCapability_AccessMode
	cscap []*csi.ControllerServiceCapability
	nscap []*csi.NodeServiceCapability
}

type GCFSDriverFeatureOptions struct {
	// FeatureLockRelease will enable the NFS lock release feature if sets to true.
	FeatureLockRelease *FeatureLockRelease
	// FeatureMaxSharesPerInstance will enable CSI driver to pack configurable number of max shares per Filestore instance (multishare)
	FeatureMaxSharesPerInstance     *FeatureMaxSharesPerInstance
	FeatureStateful                 *FeatureStateful
	FeatureMultishareBackups        *FeatureMultishareBackups
	FeatureNFSExportOptionsOnCreate *FeatureNFSExportOptionsOnCreate
	FeatureNFSv4Support             *FeatureNFSv4Support
	FeatureVolumePools              *FeatureVolumePools
}

type FeatureVolumePools struct {
	Enabled      bool
	QuotaEnabled bool
	// WarmEnabled lets CreateVolume return WARM and COLD volume pool volumes
	// without a mount point, makes ControllerPublishVolume transition WARM
	// volumes to HOT and unfreeze COLD volumes, and makes
	// ControllerUnpublishVolume move volume pool volumes to WARM when their
	// last IP ACL entry is removed (or when their IP ACLs are already empty),
	// so idle volumes can be automatically frozen after the pool's
	// auto_freeze_delay. It takes effect only with Enabled; when disabled,
	// ControllerPublishVolume returns FailedPrecondition for WARM and COLD
	// volumes without mutating them.
	WarmEnabled bool
	// KubeClient lets the controller look up Kubernetes Nodes, to find the IP
	// address that volume pool volumes are published to. NewGCFSDriver requires
	// it when RunController and Enabled are both set and ControllerServer is
	// nil. The driver's main always sets it.
	KubeClient kubernetes.Interface
}

type FeatureMultishareBackups struct {
	Enabled bool
}

type FeatureNFSExportOptionsOnCreate struct {
	Enabled bool
}

type FeatureNFSv4Support struct {
	Enabled bool
}

type FeatureStateful struct {
	Enabled      bool
	KubeAPIQPS   float64
	KubeAPIBurst int
	KubeConfig   string
	ResyncPeriod time.Duration

	LeaderElection              bool
	LeaderElectionNamespace     string
	LeaderElectionLeaseDuration time.Duration
	LeaderElectionRenewDeadline time.Duration
	LeaderElectionRetryPeriod   time.Duration

	DriverClientSet *clientset.Clientset
	ShareLister     listers.ShareInfoLister
}

type FeatureLockRelease struct {
	Enabled    bool
	Standalone bool
	Config     *lockrelease.LockReleaseControllerConfig
}

type FeatureMaxSharesPerInstance struct {
	Enabled                          bool
	DescOverrideMaxSharesPerInstance string
	DescOverrideMinShareSizeGB       string
	KubeClient                       *kubernetes.Clientset
	CoreInformerResync               time.Duration
}

var (
	defaultVolumeAccessModes = []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
	}
	defaultControllerServiceCapabilities = []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
	}
)

func newBaseDriver(config *GCFSDriverConfig) *GCFSDriver {
	driver := &GCFSDriver{
		config: config,
		vcap:   map[csi.VolumeCapability_AccessMode_Mode]*csi.VolumeCapability_AccessMode{},
	}
	driver.addVolumeCapabilityAccessModes(defaultVolumeAccessModes)
	return driver
}

func NewGCFSDriver(config *GCFSDriverConfig) (*GCFSDriver, error) {
	if config.Name == "" {
		return nil, fmt.Errorf("driver name missing")
	}
	if config.Version == "" {
		return nil, fmt.Errorf("driver version missing")
	}
	if !config.RunController && !config.RunNode {
		return nil, fmt.Errorf("must run at least one controller or node service")
	}
	pscMode := PSCEndpointModeAuto
	if config.PSCEndpointCreationMode != "" {
		validated, err := ValidatePSCEndpointMode(config.PSCEndpointCreationMode)
		if err != nil {
			return nil, err
		}
		pscMode = validated
	}

	driver := newBaseDriver(config)

	// Setup RPC servers
	driver.ids = newIdentityServer(driver)
	if config.RunNode {
		nscap := []csi.NodeServiceCapability_RPC_Type{
			csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
			csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		}
		ns, err := newNodeServer(driver, config.Mounter, config.MetadataService, config.FeatureOptions)
		if err != nil {
			return nil, err
		}
		driver.ns = ns
		driver.addNodeServiceCapabilities(nscap)
	}
	if config.RunController {
		var nodes *volumePoolNodes
		csc := append([]csi.ControllerServiceCapability_RPC_Type(nil), defaultControllerServiceCapabilities...)
		if config.ControllerServer == nil && config.FeatureOptions != nil && config.FeatureOptions.FeatureVolumePools != nil && config.FeatureOptions.FeatureVolumePools.Enabled {
			if config.FeatureOptions.FeatureVolumePools.KubeClient == nil {
				return nil, fmt.Errorf("volume pools feature requires a Kubernetes client when running controller service")
			}
			nodes = newVolumePoolNodes(config.FeatureOptions.FeatureVolumePools.KubeClient)
			// Volume pool volumes are published to nodes through their IP ACLs,
			// read-only if the request asks for it.
			csc = append(csc,
				csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
				csi.ControllerServiceCapability_RPC_PUBLISH_READONLY)
		}
		driver.addControllerServiceCapabilities(csc)

		if config.ControllerServer != nil {
			driver.cs = config.ControllerServer
		} else {
			if config.FeatureOptions != nil && config.FeatureOptions.FeatureStateful != nil && config.FeatureOptions.FeatureStateful.Enabled {
				driver.recon, driver.factory, driver.coreFactory, driver.driverFactory = initMultishareReconciler(config)
			}
			// Configure controller server
			driver.cs = newControllerServer(&controllerServerConfig{
				driver:            driver,
				fileService:       config.Cloud.File,
				cloud:             config.Cloud,
				volumeLocks:       util.NewVolumeLocks(),
				enableMultishare:  config.EnableMultishare,
				reconciler:        config.Reconciler,
				metricsManager:    config.Metrics,
				ecfsDescription:   config.EcfsDescription,
				isRegional:        config.IsRegional,
				clusterName:       config.ClusterName,
				features:          config.FeatureOptions,
				extraVolumeLabels: config.ExtraVolumeLabels,
				tagManager:        config.TagManager,
				volumePoolNodes:   nodes,
				pscEndpointMode:   pscMode,
			})
		}
	}

	return driver, nil
}

func (driver *GCFSDriver) addVolumeCapabilityAccessModes(vc []csi.VolumeCapability_AccessMode_Mode) error {
	for _, c := range vc {
		klog.Infof("Enabling volume access mode: %v", c.String())
		mode := NewVolumeCapabilityAccessMode(c)
		driver.vcap[mode.Mode] = mode
	}
	return nil
}

func (driver *GCFSDriver) validateVolumeCapabilities(caps []*csi.VolumeCapability) error {
	if len(caps) == 0 {
		return fmt.Errorf("volume capabilities must be provided")
	}

	for _, c := range caps {
		if err := driver.validateVolumeCapability(c); err != nil {
			return err
		}
	}
	return nil
}

func (driver *GCFSDriver) validateVolumeCapability(c *csi.VolumeCapability) error {
	if c == nil {
		return fmt.Errorf("volume capability must be provided")
	}

	// Validate access mode
	accessMode := c.GetAccessMode()
	if accessMode == nil {
		return fmt.Errorf("volume capability access mode not set")
	}
	if driver.vcap[accessMode.Mode] == nil {
		return fmt.Errorf("driver does not support access mode: %v", accessMode.Mode.String())
	}

	// Validate access type
	accessType := c.GetAccessType()
	if accessType == nil {
		return fmt.Errorf("volume capability access type not set")
	}
	mountType := c.GetMount()
	if mountType == nil {
		return fmt.Errorf("driver only supports mount access type volume capability")
	}
	if mountType.FsType != "" {
		// TODO: uncomment after https://github.com/kubernetes-csi/external-provisioner/issues/328 is fixed.
		// return fmt.Errorf("driver does not support fstype %v", mountType.FsType)
	}
	// TODO: check if we want to whitelist/blacklist certain mount options
	return nil
}

func (driver *GCFSDriver) addControllerServiceCapabilities(cl []csi.ControllerServiceCapability_RPC_Type) error {
	var csc []*csi.ControllerServiceCapability
	for _, c := range cl {
		klog.Infof("Enabling controller service capability: %v", c.String())
		csc = append(csc, NewControllerServiceCapability(c))
	}
	driver.cscap = csc
	return nil
}

func (driver *GCFSDriver) addNodeServiceCapabilities(nl []csi.NodeServiceCapability_RPC_Type) error {
	var nsc []*csi.NodeServiceCapability
	for _, n := range nl {
		klog.Infof("Enabling node service capability: %v", n.String())
		nsc = append(nsc, NewNodeServiceCapability(n))
	}
	driver.nscap = nsc
	return nil
}

func (driver *GCFSDriver) ValidateControllerServiceRequest(c csi.ControllerServiceCapability_RPC_Type) error {
	if c == csi.ControllerServiceCapability_RPC_UNKNOWN {
		return nil
	}

	for _, cap := range driver.cscap {
		if c == cap.GetRpc().Type {
			return nil
		}
	}

	return status.Error(codes.InvalidArgument, "Invalid controller service request")
}

func runShutdownSequence(hook func(), hookTimeout time.Duration, stopFn, forceStopFn func(), grpcTimeout time.Duration) {
	if hook != nil {
		hookDone := make(chan struct{})
		go func() {
			defer close(hookDone)
			hook()
		}()
		select {
		case <-hookDone:
		case <-time.After(hookTimeout):
			klog.Warningf("shutdown hook did not complete within %v, proceeding with gRPC stop", hookTimeout)
		}
	}
	stopped := make(chan struct{})
	go func() {
		stopFn()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(grpcTimeout):
		klog.Warningf("gRPC server did not stop within %v, forcing stop", grpcTimeout)
		forceStopFn()
	}
}

func (driver *GCFSDriver) Run(endpoint string) {
	if driver.config.ShutdownHook != nil {
		sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopSignals()
		driver.run(endpoint, sigCtx, stopSignals)
		return
	}
	driver.run(endpoint, nil, nil)
}

func (driver *GCFSDriver) run(endpoint string, sigCtx context.Context, stopSignals func()) {
	klog.Infof("Running driver: %v", driver.config.Name)

	type runnableController interface {
		Run(stopCh <-chan struct{})
	}

	if driver.config.RunController {
		if driver.recon != nil {
			runMultishareReconciler(driver.config, driver.recon, driver.factory, driver.coreFactory, driver.driverFactory)
		}

		klog.Infof("runcontroller %v", driver.config.RunController)
		if runner, ok := driver.cs.(runnableController); ok {
			if sigCtx != nil {
				go runner.Run(sigCtx.Done())
			} else {
				go func() {
					stopCh := make(chan struct{})
					go runner.Run(stopCh)

					// ...until SIGINT
					c := make(chan os.Signal, 1)
					signal.Notify(c, os.Interrupt)
					<-c
					close(stopCh)
				}()
			}
		}
	}

	// Start the nonblocking GRPC.
	s := NewNonBlockingGRPCServer()
	s.Start(endpoint, driver.ids, driver.cs, driver.ns)

	const (
		shutdownHookTimeout     = 5 * time.Second
		grpcGracefulStopTimeout = 10 * time.Second
	)
	if driver.config.ShutdownHook != nil && sigCtx != nil {
		serverDone := make(chan struct{})
		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)
			if stopSignals != nil {
				defer stopSignals()
			}
			select {
			case <-sigCtx.Done():
				// Restore default OS signal handling immediately so a second signal
				// can terminate the process if shutdown stalls.
				if stopSignals != nil {
					stopSignals()
				}
				// Run ShutdownHook first so per-tenant contexts cancel and active
				// LRO polls unwind before GracefulStop waits on handlers.
				runShutdownSequence(driver.config.ShutdownHook, shutdownHookTimeout, s.Stop, s.ForceStop, grpcGracefulStopTimeout)
			case <-serverDone:
			}
		}()
		defer func() {
			close(serverDone)
			<-shutdownDone
		}()
	}

	if driver.config.RunNode && driver.config.FeatureOptions.FeatureLockRelease.Enabled && !driver.config.FeatureOptions.FeatureLockRelease.Standalone {
		// Start the lock release controller on node driver.
		driver.ns.(*nodeServer).lockReleaseController.Run(context.Background())
	}
	s.Wait()
}

func initMultishareReconciler(driverConfig *GCFSDriverConfig) (*MultishareReconciler, fsInformers.SharedInformerFactory, informers.SharedInformerFactory, fsInformers.SharedInformerFactory) {
	config, err := util.BuildConfig(driverConfig.FeatureOptions.FeatureStateful.KubeConfig)
	if err != nil {
		klog.Error(err.Error())
		os.Exit(1)
	}
	config.QPS = (float32)(driverConfig.FeatureOptions.FeatureStateful.KubeAPIQPS)
	config.Burst = driverConfig.FeatureOptions.FeatureStateful.KubeAPIBurst

	configProtobuf := rest.CopyConfig(config)
	configProtobuf.ContentType = runtime.ContentTypeProtobuf
	kubeClient, err := kubernetes.NewForConfig(configProtobuf)
	if err != nil {
		klog.Error(err.Error())
		os.Exit(1)
	}
	fsClient, err := clientset.NewForConfig(config)
	if err != nil {
		klog.Error(err.Error())
		os.Exit(1)
	}
	driverfsClient, err := clientset.NewForConfig(config)
	if err != nil {
		klog.Error(err.Error())
		os.Exit(1)
	}

	resyncPeriod := driverConfig.FeatureOptions.FeatureStateful.ResyncPeriod
	factory := fsInformers.NewSharedInformerFactoryWithOptions(fsClient, resyncPeriod, fsInformers.WithNamespace(util.ManagedFilestoreCSINamespace))
	coreFactory := informers.NewSharedInformerFactory(kubeClient, resyncPeriod)
	driverFactory := fsInformers.NewSharedInformerFactoryWithOptions(driverfsClient, resyncPeriod, fsInformers.WithNamespace(util.ManagedFilestoreCSINamespace))
	sharescheme.AddToScheme(scheme.Scheme)

	recon := NewMultishareReconciler(
		fsClient,
		driverConfig,
		factory.Multishare().V1().ShareInfos(),
		factory.Multishare().V1().InstanceInfos(),
		coreFactory.Storage().V1().StorageClasses().Lister(),
	)
	driverConfig.Reconciler = recon
	driverConfig.FeatureOptions.FeatureStateful.DriverClientSet = driverfsClient
	driverConfig.FeatureOptions.FeatureStateful.ShareLister = driverFactory.Multishare().V1().ShareInfos().Lister()

	if err := ensureCustomResourceDefinitionsExist(fsClient); err != nil {
		klog.Errorf("Exiting due to failure to ensure CRDs exist during startup: %+v", err)
		os.Exit(1)
	}

	return recon, factory, coreFactory, driverFactory
}

func runMultishareReconciler(driverConfig *GCFSDriverConfig, recon *MultishareReconciler, factory fsInformers.SharedInformerFactory, coreFactory informers.SharedInformerFactory, driverFactory fsInformers.SharedInformerFactory) {

	run := func(context.Context) {
		// run...
		stopCh := make(chan struct{})
		factory.Start(stopCh)
		coreFactory.Start(stopCh)
		driverFactory.Start(stopCh)
		go recon.Run(stopCh)

		// ...until SIGINT
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt)
		<-c
		close(stopCh)
	}

	statefulConfig := driverConfig.FeatureOptions.FeatureStateful

	if !statefulConfig.LeaderElection {
		go run(context.TODO())
	} else {
		go func() {
			lockName := "filestore-stateful-leader"
			config, err := util.BuildConfig(driverConfig.FeatureOptions.FeatureStateful.KubeConfig)
			if err != nil {
				klog.Fatal(err.Error())
			}
			config.ContentType = runtime.ContentTypeProtobuf

			leClient, err := kubernetes.NewForConfig(config)
			if err != nil {
				klog.Fatalf("Failed to create leaderelection client: %v", err)
			}
			le := leaderelection.NewLeaderElection(leClient, lockName, run)
			if statefulConfig.LeaderElectionNamespace != "" {
				le.WithNamespace(statefulConfig.LeaderElectionNamespace)
			}
			le.WithLeaseDuration(statefulConfig.LeaderElectionLeaseDuration)
			le.WithRenewDeadline(statefulConfig.LeaderElectionRenewDeadline)
			le.WithRetryPeriod(statefulConfig.LeaderElectionRetryPeriod)
			if err := le.Run(); err != nil {
				klog.Fatalf("Failed to initialize leader election: %v", err)
			}
		}()
	}
}

// Checks that the ShareInfo v1 CRDs exist.
func ensureCustomResourceDefinitionsExist(client *clientset.Clientset) error {
	condition := func() (bool, error) {
		var err error

		// scoping to an empty namespace makes `List` work across all namespaces
		_, err = client.MultishareV1().ShareInfos(util.ManagedFilestoreCSINamespace).List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			klog.Errorf("Failed to list v1 shareinfos with error=%+v", err)
			return false, nil
		}

		return true, nil
	}

	maxMs := (5 * time.Second).Milliseconds()
	if maxMs < crdCheckInitialDurationMs {
		maxMs = crdCheckInitialDurationMs
	}
	steps := int(math.Ceil(math.Log(float64(maxMs)/crdCheckInitialDurationMs) / math.Log(crdCheckRetryFactor)))
	if steps < 1 {
		steps = 1
	}
	backoff := wait.Backoff{
		Duration: crdCheckInitialDurationMs * time.Millisecond,
		Factor:   crdCheckRetryFactor,
		Steps:    steps,
	}
	if err := wait.ExponentialBackoff(backoff, condition); err != nil {
		return err
	}

	return nil
}
