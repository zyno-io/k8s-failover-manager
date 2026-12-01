/*
Copyright 2026 Signal24.

Licensed under the MIT License.
See LICENSE file in the project root for full license text.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FailoverAction defines a single action to execute during a transition.
// Exactly one action configuration must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.http) ? 1 : 0) + (has(self.job) ? 1 : 0) + (has(self.scale) ? 1 : 0) + (has(self.waitReady) ? 1 : 0) + (has(self.waitRemote) ? 1 : 0) + (has(self.tcpDisconnect) ? 1 : 0) == 1",message="exactly one action configuration must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.ignoreFailure) || !self.ignoreFailure || (!has(self.tcpDisconnect) && (!has(self.required) || !self.required))",message="a required or tcpDisconnect action cannot ignore failure"
type FailoverAction struct {
	// name is a human-readable identifier for this action.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// http defines an HTTP request action.
	// +optional
	HTTP *HTTPAction `json:"http,omitempty"`

	// job defines a Kubernetes Job action.
	// +optional
	Job *JobAction `json:"job,omitempty"`

	// scale defines a scale action for a Deployment or StatefulSet.
	// +optional
	Scale *ScaleAction `json:"scale,omitempty"`

	// waitReady waits for a Deployment or StatefulSet to become fully ready.
	// +optional
	WaitReady *WaitReadyAction `json:"waitReady,omitempty"`

	// waitRemote waits for the remote cluster to reach a specific phase or complete a named action.
	// +optional
	WaitRemote *WaitRemoteAction `json:"waitRemote,omitempty"`

	// tcpDisconnect closes an exact TCP destination on the listed local client nodes.
	// +optional
	TCPDisconnect *TCPDisconnectAction `json:"tcpDisconnect,omitempty"`

	// required prevents manual skips and pins the pre-action configuration for the transition.
	// +optional
	Required bool `json:"required,omitempty"`

	// ignoreFailure allows the pipeline to continue even if this action fails.
	// +optional
	IgnoreFailure bool `json:"ignoreFailure,omitempty"`

	// maxRetries overrides the default number of transient-error retries for this action. Defaults to 5.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	MaxRetries *int32 `json:"maxRetries,omitempty"`

	// retryIntervalSeconds overrides the default retry/poll interval for this action. Defaults to 5.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	RetryIntervalSeconds *int64 `json:"retryIntervalSeconds,omitempty"`
}

// TCPDisconnectAction closes an inventoried, kernel-visible TCP peer.
type TCPDisconnectAction struct {
	// address is the exact old peer IP.
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`

	// port is the old peer destination port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// nodes contains the expected local client nodes, including nodes without an available agent.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	Nodes []string `json:"nodes"`
}

// HTTPAction defines an HTTP request to execute.
type HTTPAction struct {
	// url is the target URL.
	// +required
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// method is the HTTP method. Defaults to GET.
	// +optional
	// +kubebuilder:default=GET
	Method string `json:"method,omitempty"`

	// headers are additional HTTP headers to include.
	// +optional
	Headers map[string]string `json:"headers,omitempty"`

	// body is the request body.
	// +optional
	Body *string `json:"body,omitempty"`

	// timeoutSeconds is the HTTP request timeout. Defaults to 30.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}

// JobAction defines a Kubernetes Job to run.
type JobAction struct {
	// image is the container image to use.
	// +required
	Image string `json:"image"`

	// command overrides the container entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// args passes arguments to the container entrypoint or command.
	// +optional
	Args []string `json:"args,omitempty"`

	// script wraps the provided script in /bin/sh -c.
	// +optional
	Script *string `json:"script,omitempty"`

	// env defines environment variables for the Job container.
	// +optional
	Env []EnvVar `json:"env,omitempty"`

	// workingDir is an absolute directory in the container.
	// +optional
	// +kubebuilder:validation:Pattern="^/"
	WorkingDir string `json:"workingDir,omitempty"`

	// fileMounts projects existing Secrets and ConfigMaps into the Job's namespace.
	// +optional
	// +listType=map
	// +listMapKey=mountPath
	// +kubebuilder:validation:MaxItems=16
	FileMounts []JobFileMount `json:"fileMounts,omitempty"`

	// podLabels labels the Job pod for policies such as scoped mesh access.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// serviceAccountName is the service account for the Job pod.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// automountServiceAccountToken overrides ServiceAccount token mounting for this Job.
	// +optional
	AutomountServiceAccountToken *bool `json:"automountServiceAccountToken,omitempty"`

	// runAsUser opts in to Restricted Pod Security settings and runs the Job as this UID.
	// The image and command must support the chosen non-root UID.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RunAsUser *int64 `json:"runAsUser,omitempty"`

	// activeDeadlineSeconds is the Job timeout. Defaults to 300.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ActiveDeadlineSeconds *int64 `json:"activeDeadlineSeconds,omitempty"`

	// maxRetries maps to Job backoffLimit. Defaults to 0 (no retry).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	MaxRetries *int32 `json:"maxRetries,omitempty"`
}

// JobFileMount is a read-only mount of a Secret or ConfigMap in the Job namespace.
// +kubebuilder:validation:XValidation:rule="(has(self.secret) ? 1 : 0) + (has(self.configMap) ? 1 : 0) == 1",message="exactly one file source must be set"
type JobFileMount struct {
	// mountPath is the directory where Kubernetes projects the selected keys.
	// +required
	// +kubebuilder:validation:Pattern="^/[^/]"
	MountPath string `json:"mountPath"`

	// secret selects an existing Secret and optional keys.
	// +optional
	Secret *JobSecretFiles `json:"secret,omitempty"`

	// configMap selects an existing ConfigMap and optional keys.
	// +optional
	ConfigMap *JobConfigMapFiles `json:"configMap,omitempty"`
}

// JobSecretFiles describes the Secret files to project into the Job.
type JobSecretFiles struct {
	// +kubebuilder:validation:MinLength=1
	SecretName string       `json:"secretName"`
	Items      []JobFileKey `json:"items,omitempty"`
}

// JobConfigMapFiles describes the ConfigMap files to project into the Job.
type JobConfigMapFiles struct {
	// +kubebuilder:validation:MinLength=1
	Name  string       `json:"name"`
	Items []JobFileKey `json:"items,omitempty"`
}

// JobFileKey maps an existing source key to a relative file name.
type JobFileKey struct {
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// ScaleAction defines a scale operation on a Deployment or StatefulSet.
// +kubebuilder:validation:XValidation:rule="has(self.replicas) != has(self.minReplicas)",message="set exactly one of replicas or minReplicas"
type ScaleAction struct {
	// kind is the resource kind: "Deployment" or "StatefulSet".
	// +required
	// +kubebuilder:validation:Enum=Deployment;StatefulSet
	Kind string `json:"kind"`

	// name is the resource name.
	// +required
	Name string `json:"name"`

	// replicas sets the exact replica count.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// minReplicas raises the current replica count to at least this value.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// waitReady causes the action to poll until the resource is fully ready after scaling.
	// +optional
	WaitReady bool `json:"waitReady,omitempty"`

	// timeoutSeconds is how long to wait for readiness when waitReady is true. Defaults to 300.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}

// WaitReadyAction waits for a Deployment or StatefulSet to have all replicas ready.
type WaitReadyAction struct {
	// kind is the resource kind: "Deployment" or "StatefulSet".
	// +required
	// +kubebuilder:validation:Enum=Deployment;StatefulSet
	Kind string `json:"kind"`

	// name is the resource name.
	// +required
	Name string `json:"name"`

	// timeoutSeconds is how long to wait before failing. Defaults to 300.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}

// WaitRemoteAction waits for the remote cluster to reach a specific phase or complete a named action.
// Exactly one of phase or actionName must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.phase) ? 1 : 0) + (has(self.actionName) ? 1 : 0) == 1",message="exactly one of phase or actionName must be set"
type WaitRemoteAction struct {
	// phase waits for the remote cluster's transition to reach or pass this phase.
	// An empty string means idle (no transition in progress).
	// +optional
	Phase *FailoverPhase `json:"phase,omitempty"`

	// actionName waits for a named action on the remote cluster to complete.
	// +optional
	ActionName *string `json:"actionName,omitempty"`

	// connectTimeoutSeconds is the timeout for connecting to the remote cluster. Defaults to 10.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ConnectTimeoutSeconds *int64 `json:"connectTimeoutSeconds,omitempty"`

	// actionTimeoutSeconds is the timeout for waiting for the condition. Defaults to 300.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ActionTimeoutSeconds *int64 `json:"actionTimeoutSeconds,omitempty"`
}

// EnvVar supplies a literal value or a reference to a value in the Job namespace.
// +kubebuilder:validation:XValidation:rule="!has(self.valueFrom) || !has(self.value) || size(self.value) == 0",message="a reference cannot be used with a non-empty literal value"
type EnvVar struct {
	Name string `json:"name"`
	// +optional
	Value     string          `json:"value"`
	ValueFrom *JobEnvValueRef `json:"valueFrom,omitempty"`
}

// JobEnvValueRef selects one required existing Secret or ConfigMap key.
// +kubebuilder:validation:XValidation:rule="(has(self.secretKeyRef) ? 1 : 0) + (has(self.configMapKeyRef) ? 1 : 0) == 1",message="exactly one value source must be set"
type JobEnvValueRef struct {
	SecretKeyRef    *JobKeyRef `json:"secretKeyRef,omitempty"`
	ConfigMapKeyRef *JobKeyRef `json:"configMapKeyRef,omitempty"`
}

// JobKeyRef identifies a key in an existing object in the Job namespace.
type JobKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// TransitionActions defines pre/post actions for a specific transition event.
// Action names should be unique across preActions and postActions when they are
// referenced by waitRemote.actionName.
// +kubebuilder:validation:XValidation:rule="!has(self.postActions) || self.postActions.all(a, !has(a.tcpDisconnect) && (!has(a.required) || !a.required))",message="required and tcpDisconnect actions belong in preActions"
type TransitionActions struct {
	// preActions are executed before the Service update.
	// +optional
	PreActions []FailoverAction `json:"preActions,omitempty"`

	// postActions are executed after connection flushing.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	PostActions []FailoverAction `json:"postActions,omitempty"`
}

// ClusterTarget defines a target address and transition hooks for a cluster.
type ClusterTarget struct {
	// primaryModeAddress is the address the local Service gets set to in primary mode.
	// +required
	// +kubebuilder:validation:MinLength=1
	PrimaryModeAddress string `json:"primaryModeAddress"`

	// failoverModeAddress is the address the local Service gets set to in failover mode.
	// +required
	// +kubebuilder:validation:MinLength=1
	FailoverModeAddress string `json:"failoverModeAddress"`

	// onFailover defines actions to run when transitioning to failover.
	// +optional
	OnFailover *TransitionActions `json:"onFailover,omitempty"`

	// onFailback defines actions to run when transitioning back to primary.
	// +optional
	OnFailback *TransitionActions `json:"onFailback,omitempty"`
}

// Port defines a port mapping for the failover service.
type Port struct {
	// name is the name of the port (must be an IANA service name).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9\-]*[a-z0-9])?$`
	Name string `json:"name"`

	// port is the port number.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// protocol is the protocol for the port. Defaults to TCP.
	// +optional
	// +kubebuilder:default=TCP
	// +kubebuilder:validation:Enum=TCP;UDP;SCTP
	Protocol string `json:"protocol,omitempty"`
}

// RemoteState holds the last known state of the remote cluster's FailoverService.
type RemoteState struct {
	// failoverActive indicates whether failover is active on the remote cluster.
	// +optional
	FailoverActive bool `json:"failoverActive,omitempty"`

	// activeCluster is the cluster ID that last completed a transition on the remote.
	// +optional
	ActiveCluster string `json:"activeCluster,omitempty"`

	// activeGeneration is the remote cluster's system-managed generation counter.
	// +optional
	ActiveGeneration int64 `json:"activeGeneration,omitempty"`

	// lastSyncTime is the last time the remote state was synced.
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`

	// clusterID is the unique identifier of the remote cluster.
	// +optional
	ClusterID string `json:"clusterID,omitempty"`

	// specChangeTime is the timestamp when the remote cluster's spec.failoverActive last changed.
	// +optional
	SpecChangeTime *metav1.Time `json:"specChangeTime,omitempty"`
}

// FailoverPhase represents the current phase of a transition.
// +kubebuilder:validation:Enum="";ExecutingPreActions;UpdatingResources;FlushingConnections;ExecutingPostActions
type FailoverPhase string

const (
	PhaseIdle                 FailoverPhase = ""
	PhaseExecutingPreActions  FailoverPhase = "ExecutingPreActions"
	PhaseUpdatingResources    FailoverPhase = "UpdatingResources"
	PhaseFlushingConnections  FailoverPhase = "FlushingConnections"
	PhaseExecutingPostActions FailoverPhase = "ExecutingPostActions"
)

// PhaseOrder returns a numeric ordering for phases (higher = further along).
func PhaseOrder(p FailoverPhase) int {
	switch p {
	case PhaseIdle:
		return 0
	case PhaseExecutingPreActions:
		return 1
	case PhaseUpdatingResources:
		return 2
	case PhaseFlushingConnections:
		return 3
	case PhaseExecutingPostActions:
		return 4
	default:
		return -1
	}
}

// TransitionStatus tracks the progress of a failover transition.
type TransitionStatus struct {
	// operation is the accepted coordinated request, retained until completion.
	// +optional
	Operation *OperationRequest `json:"operation,omitempty"`

	// operationProfileDigest pins the addresses, ports and hooks for a coordinated run.
	// +optional
	OperationProfileDigest string `json:"operationProfileDigest,omitempty"`

	// phase is the current phase of the transition.
	// +optional
	Phase FailoverPhase `json:"phase,omitempty"`

	// targetDirection is either "failover" or "failback".
	// +optional
	TargetDirection string `json:"targetDirection,omitempty"`

	// oldAddressSnapshot is the address that was active when this transition started.
	// Used by connection flushing to avoid spec-edit races mid-transition.
	// +optional
	OldAddressSnapshot string `json:"oldAddressSnapshot,omitempty"`

	// newAddressSnapshot is the address selected for this transition at start time.
	// Used for service updates to avoid spec-edit races mid-transition.
	// +optional
	NewAddressSnapshot string `json:"newAddressSnapshot,omitempty"`

	// transitionID is a unique identifier for this transition, used to prevent
	// Job name collisions across transitions. Derived from the transition start time.
	// +optional
	TransitionID string `json:"transitionID,omitempty"`

	// currentActionIndex is the index of the current action being executed.
	// +optional
	CurrentActionIndex int `json:"currentActionIndex"`

	// preActionResults tracks the status of each pre-action.
	// +optional
	PreActionResults []ActionResult `json:"preActionResults,omitempty"`

	// requiredPreActionsDigest pins pre-actions when they contain a required action.
	// +optional
	RequiredPreActionsDigest string `json:"requiredPreActionsDigest,omitempty"`

	// postActionResults tracks the status of each post-action.
	// +optional
	PostActionResults []ActionResult `json:"postActionResults,omitempty"`

	// startedAt is when the transition began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// connectionKill tracks connection kill progress during the FlushingConnections phase.
	// +optional
	ConnectionKill *ConnectionKillStatus `json:"connectionKill,omitempty"`

	// eventName links this transition to its FailoverEvent resource.
	// +optional
	EventName string `json:"eventName,omitempty"`
}

// ConnectionKillStatus tracks the progress of connection killing during a transition.
type ConnectionKillStatus struct {
	// signalSent indicates whether the kill signal has been sent.
	// +optional
	SignalSent bool `json:"signalSent,omitempty"`

	// killToken is the unique token for this kill operation, used to match ACKs.
	// +optional
	KillToken string `json:"killToken,omitempty"`

	// expectedNodes is the list of node names that should ACK the kill.
	// +optional
	ExpectedNodes []string `json:"expectedNodes,omitempty"`

	// ackedNodes is the list of nodes that have successfully ACKed.
	// +optional
	AckedNodes []string `json:"ackedNodes,omitempty"`

	// signaledAt is when the kill signal was sent.
	// +optional
	SignaledAt *metav1.Time `json:"signaledAt,omitempty"`
}

// ActionResult tracks the status of a single action execution.
type ActionResult struct {
	// name is the action name.
	// +required
	Name string `json:"name"`

	// status is one of: Pending, Running, Succeeded, Failed, Skipped.
	// +required
	Status string `json:"status"`

	// message contains additional details.
	// +optional
	Message string `json:"message,omitempty"`

	// startedAt is when this action started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// completedAt is when this action finished.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// jobName is the name of the Job created for job-type actions.
	// +optional
	JobName string `json:"jobName,omitempty"`

	// retryCount tracks how many transient errors have occurred for this action.
	// +optional
	RetryCount int `json:"retryCount,omitempty"`
}

const (
	ActionStatusPending   = "Pending"
	ActionStatusRunning   = "Running"
	ActionStatusSucceeded = "Succeeded"
	ActionStatusFailed    = "Failed"
	ActionStatusSkipped   = "Skipped"
)

// OperationRequest asks the coordinator to execute one stateful handoff.
type OperationRequest struct {
	// mode selects the operation policy. Emergency is reserved until independent fencing is supported.
	// +kubebuilder:validation:Enum=Planned;Emergency
	Mode string `json:"mode"`

	// target selects the site to make active.
	// +kubebuilder:validation:Enum=Primary;Failover
	Target string `json:"target"`

	// token is the exact current status.operationToken. It can be used only once.
	// +kubebuilder:validation:Pattern=`^[0-9a-f-]{36}$`
	Token string `json:"token"`
}

const (
	OperationModePlanned    = "Planned"
	OperationTargetFailover = "Failover"
)

// ExternalNameAlias is a pre-existing Service delegated to one coordinated profile.
type ExternalNameAlias struct {
	// name identifies a Service in the FailoverService namespace.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9\-]*[a-z0-9])?$`
	Name string `json:"name"`
	// cluster selects the local or configured peer Kubernetes API.
	// +kubebuilder:validation:Enum=Local;Peer
	Cluster string `json:"cluster"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	PrimaryAddress string `json:"primaryAddress"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	FailoverAddress string `json:"failoverAddress"`
}

const AliasPeer = "Peer"

// FailoverServiceSpec defines the desired state of FailoverService.
// +kubebuilder:validation:XValidation:rule="!has(self.operation) || has(self.coordinatorClusterID)",message="operation requires a coordinator"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinatorClusterID) || !has(self.failoverActive) || !self.failoverActive",message="use operation to change the active site of a coordinated service"
// +kubebuilder:validation:XValidation:rule="has(self.coordinatorClusterID) == has(oldSelf.coordinatorClusterID)",message="the coordination mode is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinatorClusterID) || (self.primaryCluster.primaryModeAddress == oldSelf.primaryCluster.primaryModeAddress && self.primaryCluster.failoverModeAddress == oldSelf.primaryCluster.failoverModeAddress && self.failoverCluster.primaryModeAddress == oldSelf.failoverCluster.primaryModeAddress && self.failoverCluster.failoverModeAddress == oldSelf.failoverCluster.failoverModeAddress)",message="coordinated service addresses are immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.aliases) || has(self.coordinatorClusterID)",message="delegated aliases require a coordinator"
// +kubebuilder:validation:XValidation:rule="has(self.aliases) == has(oldSelf.aliases)",message="the alias publication mode is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.externalPublication) || !self.externalPublication || (has(self.coordinatorClusterID) && !has(self.aliases))",message="external publication requires a coordinator and cannot be combined with aliases"
// +kubebuilder:validation:XValidation:rule="(has(self.externalPublication) && self.externalPublication) == (has(oldSelf.externalPublication) && oldSelf.externalPublication)",message="the external publication mode is immutable"
type FailoverServiceSpec struct {
	// aliases replaces the generated Service with a group of existing, delegated ExternalName Services.
	// +optional
	// +listType=map
	// +listMapKey=cluster
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="delegated aliases are immutable"
	Aliases []ExternalNameAlias `json:"aliases,omitempty"`

	// externalPublication delegates publication to the final required pre-action Job.
	// No Kubernetes Service or EndpointSlice is managed for this profile.
	// +optional
	ExternalPublication bool `json:"externalPublication,omitempty"`

	// coordinatorClusterID enables coordinated operation requests on the named controller.
	// Publish exactly one authoritative FailoverService, with metadata.name equal to serviceName.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="coordinatorClusterID is immutable"
	CoordinatorClusterID string `json:"coordinatorClusterID,omitempty"`

	// operation is the requested planned handoff. Submit it using the current status.operationToken.
	// +optional
	Operation *OperationRequest `json:"operation,omitempty"`

	// serviceName identifies the profile and names its generated Service when applicable.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9\-]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="serviceName is immutable"
	ServiceName string `json:"serviceName"`

	// ports defines the ports for the managed Service.
	// +required
	// +kubebuilder:validation:MinItems=1
	Ports []Port `json:"ports"`

	// failoverActive indicates whether the failover target should be active.
	// When false, traffic routes to the primary target; when true, to the failover target.
	// +optional
	FailoverActive bool `json:"failoverActive,omitempty"`

	// primaryCluster defines the primary cluster target.
	// +required
	PrimaryCluster ClusterTarget `json:"primaryCluster"`

	// failoverCluster defines the failover cluster target.
	// +required
	FailoverCluster ClusterTarget `json:"failoverCluster"`
}

// ClusterStatus tracks the observed state of a single cluster.
type ClusterStatus struct {
	// clusterID is the unique identifier for this cluster.
	// +required
	ClusterID string `json:"clusterID"`

	// appliedGeneration is the activeGeneration that this cluster has fully applied.
	// +optional
	AppliedGeneration int64 `json:"appliedGeneration,omitempty"`

	// lastAppliedTime is when this cluster last completed a transition.
	// +optional
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// phase is the current phase of this cluster's transition (empty when idle).
	// +optional
	Phase FailoverPhase `json:"phase,omitempty"`
}

// FailoverServiceStatus defines the observed state of FailoverService.
type FailoverServiceStatus struct {
	// operationToken is issued at idle and consumed atomically when an operation starts.
	// +optional
	OperationToken string `json:"operationToken,omitempty"`

	// lastCompletedOperation records the last completed coordinated request.
	// +optional
	LastCompletedOperation *OperationRequest `json:"lastCompletedOperation,omitempty"`

	// observedGeneration is the most recent generation observed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// activeCluster is the cluster ID that last completed a transition.
	// System-managed; used for conflict resolution.
	// +optional
	ActiveCluster string `json:"activeCluster,omitempty"`

	// activeGeneration is a monotonic counter incremented on each completed transition.
	// System-managed; used for conflict resolution.
	// +optional
	ActiveGeneration int64 `json:"activeGeneration,omitempty"`

	// lastTransitionTime is the last time the failover state transitioned.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// lastKnownFailoverActive is the last applied site. Legacy services use it to detect spec changes.
	// +optional
	LastKnownFailoverActive *bool `json:"lastKnownFailoverActive,omitempty"`

	// specChangeTime records when spec.failoverActive last changed value.
	// Used for timestamp-based conflict resolution tiebreaking.
	// +optional
	SpecChangeTime *metav1.Time `json:"specChangeTime,omitempty"`

	// clusters tracks per-cluster observed state for observability.
	// +listType=map
	// +listMapKey=clusterID
	// +optional
	Clusters []ClusterStatus `json:"clusters,omitempty"`

	// remoteState holds the last known state from the remote cluster.
	// +optional
	RemoteState *RemoteState `json:"remoteState,omitempty"`

	// transition tracks the progress of an in-flight transition.
	// +optional
	Transition *TransitionStatus `json:"transition,omitempty"`

	// conditions represent the current state of the FailoverService resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

const (
	// ConditionServiceReady indicates whether the managed Service is correctly configured.
	ConditionServiceReady = "ServiceReady"

	// ConditionRemoteSynced indicates whether the remote cluster is synced.
	ConditionRemoteSynced = "RemoteSynced"

	// ConditionConnectionsKilled indicates whether stale connections were killed during transition.
	ConditionConnectionsKilled = "ConnectionsKilled"

	// ConditionTransitionInProgress indicates a transition is currently in progress.
	ConditionTransitionInProgress = "TransitionInProgress"

	// ConditionActionFailed indicates an action has failed and the pipeline is halted.
	ConditionActionFailed = "ActionFailed"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.spec.serviceName`
// +kubebuilder:printcolumn:name="Failover Active",type=boolean,JSONPath=`.status.lastKnownFailoverActive`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.transition.phase`
// +kubebuilder:printcolumn:name="Active Cluster",type=string,JSONPath=`.status.activeCluster`
// +kubebuilder:printcolumn:name="Generation",type=integer,JSONPath=`.status.activeGeneration`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// FailoverService is the Schema for the failoverservices API.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.coordinatorClusterID) || self.metadata.name == self.spec.serviceName",message="a coordinated FailoverService must have the same name as its Service"
type FailoverService struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of FailoverService
	// +required
	Spec FailoverServiceSpec `json:"spec"`

	// status defines the observed state of FailoverService
	// +optional
	Status FailoverServiceStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// FailoverServiceList contains a list of FailoverService.
type FailoverServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []FailoverService `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FailoverService{}, &FailoverServiceList{})
}
