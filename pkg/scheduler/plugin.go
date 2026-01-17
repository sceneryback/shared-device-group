package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicinformer "k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	klog "k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"github.com/sceneryback/shared-device-group/pkg/apis/deviceshare/v1alpha1"
	"github.com/sceneryback/shared-device-group/pkg/devicetracker"
)

const (
	// PluginName is the name of the plugin
	PluginName = "SharedDeviceGroup"
)

// SharedDeviceGroupPlugin implements the scheduler plugin interfaces
type SharedDeviceGroupPlugin struct {
	handle          framework.Handle
	clientset       kubernetes.Interface
	dynamicClient   dynamic.Interface
	deviceTracker   *devicetracker.DeviceTracker
	groupCache      map[string]*v1alpha1.SharedDeviceGroup
	cacheMutex      sync.RWMutex
	informerFactory informers.SharedInformerFactory
}

var _ framework.FilterPlugin = &SharedDeviceGroupPlugin{}
var _ framework.ScorePlugin = &SharedDeviceGroupPlugin{}
var _ framework.PreBindPlugin = &SharedDeviceGroupPlugin{}
var _ framework.ReservePlugin = &SharedDeviceGroupPlugin{}

// New creates a new instance of the plugin
func New(obj runtime.Object, h framework.Handle) (framework.Plugin, error) {
	clientset, err := kubernetes.NewForConfig(h.KubeConfig())
	if err != nil {
		return nil, fmt.Errorf("failed to create clientset: %v", err)
	}

	dynamicClient, err := dynamic.NewForConfig(h.KubeConfig())
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %v", err)
	}

	plugin := &SharedDeviceGroupPlugin{
		handle:        h,
		clientset:     clientset,
		dynamicClient: dynamicClient,
		deviceTracker: devicetracker.NewDeviceTracker(),
		groupCache:    make(map[string]*v1alpha1.SharedDeviceGroup),
	}

	// Initialize informer factory
	plugin.informerFactory = informers.NewSharedInformerFactory(clientset, 10*time.Minute)

	// Start node informer to track node devices
	nodeInformer := plugin.informerFactory.Core().V1().Nodes().Informer()
	nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    plugin.onNodeAdd,
		UpdateFunc: plugin.onNodeUpdate,
	})

	// Start pod informer for state restoration
	podInformer := plugin.informerFactory.Core().V1().Pods().Informer()

	// Watch SharedDeviceGroup resources for deletion events
	gvr := schema.GroupVersionResource{
		Group:    "deviceshare.io",
		Version:  "v1alpha1",
		Resource: "shareddevicegroups",
	}
	groupInformer := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynamicClient, 10*time.Minute, v1.NamespaceAll, nil).ForResource(gvr).Informer()
	groupInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: plugin.onGroupDelete,
	})
	go groupInformer.Run(context.Background().Done())

	// Start informers
	go plugin.informerFactory.Start(context.Background().Done())

	// Wait for cache sync
	if !cache.WaitForCacheSync(context.Background().Done(), nodeInformer.HasSynced, podInformer.HasSynced, groupInformer.HasSynced) {
		return nil, fmt.Errorf("failed to sync informer caches")
	}

	// CRITICAL: Populate device tracker with existing nodes BEFORE accepting scheduling requests
	// The informer event handlers (onNodeAdd) run asynchronously, so we must explicitly
	// populate the tracker during initialization to avoid scheduling failures
	nodeLister := plugin.informerFactory.Core().V1().Nodes().Lister()
	allNodes, err := nodeLister.List(labels.Everything())
	if err != nil {
		klog.Warningf("Failed to list nodes for device tracker initialization: %v", err)
	} else {
		klog.Infof("Initializing device tracker with %d existing nodes", len(allNodes))
		for _, node := range allNodes {
			// Only track nodes with shared device mode label
			if mode, ok := node.Labels[v1alpha1.LabelNodeMode]; ok && mode == v1alpha1.LabelNodeModeShared {
				plugin.deviceTracker.UpdateNodeDevices(node)
				klog.Infof("Initialized device tracker for node %s", node.Name)
			}
		}
	}

	// Restore device tracker state from existing pods
	// This ensures the scheduler can recover after restarts
	podLister := plugin.informerFactory.Core().V1().Pods().Lister()
	allPods, err := podLister.List(labels.Everything())
	if err != nil {
		klog.Warningf("Failed to list pods for state restoration: %v", err)
	} else {
		// Convert []*v1.Pod to []interface{} for RestoreStateFromPods
		podInterfaces := make([]interface{}, len(allPods))
		for i, pod := range allPods {
			podInterfaces[i] = pod
		}
		if err := plugin.deviceTracker.RestoreStateFromPods(podInterfaces); err != nil {
			klog.Warningf("Failed to restore device tracker state: %v", err)
		}
	}

	klog.Infof("SharedDeviceGroup plugin initialized successfully")
	return plugin, nil
}

// Name returns the plugin name
func (p *SharedDeviceGroupPlugin) Name() string {
	return PluginName
}

// onNodeAdd handles node add events
func (p *SharedDeviceGroupPlugin) onNodeAdd(obj interface{}) {
	node := obj.(*v1.Node)

	// Only track nodes with shared device mode label
	if mode, ok := node.Labels[v1alpha1.LabelNodeMode]; !ok || mode != v1alpha1.LabelNodeModeShared {
		return
	}

	p.deviceTracker.UpdateNodeDevices(node)
	klog.V(4).Infof("Added node %s to device tracker", node.Name)
}

// onNodeUpdate handles node update events
func (p *SharedDeviceGroupPlugin) onNodeUpdate(oldObj, newObj interface{}) {
	node := newObj.(*v1.Node)

	// Only track nodes with shared device mode label
	if mode, ok := node.Labels[v1alpha1.LabelNodeMode]; !ok || mode != v1alpha1.LabelNodeModeShared {
		return
	}

	p.deviceTracker.UpdateNodeDevices(node)
	klog.V(4).Infof("Updated node %s in device tracker", node.Name)
}

// onGroupDelete handles SharedDeviceGroup deletion events
func (p *SharedDeviceGroupPlugin) onGroupDelete(obj interface{}) {
	unstructuredObj, ok := obj.(*unstructured.Unstructured)
	if !ok {
		klog.Warningf("onGroupDelete: unexpected object type: %T", obj)
		return
	}

	groupName := unstructuredObj.GetName()
	klog.Infof("SharedDeviceGroup %s deleted, unbinding from device tracker", groupName)

	// Unbind the group to release allocated devices
	p.deviceTracker.UnbindGroup(groupName)

	// Remove from cache
	p.cacheMutex.Lock()
	delete(p.groupCache, groupName)
	p.cacheMutex.Unlock()
}

// getSharedDeviceGroup fetches the SharedDeviceGroup from the API server
func (p *SharedDeviceGroupPlugin) getSharedDeviceGroup(ctx context.Context, name string) (*v1alpha1.SharedDeviceGroup, error) {
	// Check cache first
	p.cacheMutex.RLock()
	if group, ok := p.groupCache[name]; ok {
		p.cacheMutex.RUnlock()
		return group.DeepCopy(), nil
	}
	p.cacheMutex.RUnlock()

	// Fetch from API server using dynamic client
	gvr := v1alpha1.SchemeGroupVersion.WithResource("shareddevicegroups")
	unstructuredGroup, err := p.dynamicClient.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get SharedDeviceGroup %s: %v", name, err)
	}

	// Convert unstructured to typed object
	group := &v1alpha1.SharedDeviceGroup{}
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredGroup.Object, group)
	if err != nil {
		return nil, fmt.Errorf("failed to convert SharedDeviceGroup: %v", err)
	}

	// Update cache
	p.cacheMutex.Lock()
	p.groupCache[name] = group.DeepCopy()
	p.cacheMutex.Unlock()

	return group, nil
}

// Filter checks if a node has sufficient devices for the pod's group
func (p *SharedDeviceGroupPlugin) Filter(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeInfo *framework.NodeInfo) *framework.Status {
	groupName, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if !ok {
		// Pod doesn't use device groups, allow it
		return nil
	}

	node := nodeInfo.Node()
	if node == nil {
		return framework.NewStatus(framework.Error, "node not found")
	}

	// Check if node has the shared device mode label
	if mode, ok := node.Labels[v1alpha1.LabelNodeMode]; !ok || mode != v1alpha1.LabelNodeModeShared {
		return framework.NewStatus(framework.UnschedulableAndUnresolvable,
			fmt.Sprintf("node %s is not in shared device mode", node.Name))
	}

	// Get the device group
	group, err := p.getSharedDeviceGroup(ctx, groupName)
	if err != nil {
		return framework.NewStatus(framework.Error, fmt.Sprintf("failed to get device group: %v", err))
	}

	// IMPORTANT: Check in-memory device tracker first (faster and more accurate than CRD status)
	// This prevents race conditions where CRD status hasn't been updated yet by controller
	if _, boundNode, exists := p.deviceTracker.GetGroupDevices(groupName); exists {
		// Group is already bound in the tracker, only allow the bound node
		if node.Name != boundNode {
			return framework.NewStatus(framework.UnschedulableAndUnresolvable,
				fmt.Sprintf("group %s is already bound to node %s", groupName, boundNode))
		}
		klog.V(4).Infof("Node %s passes filter for pod %s/%s with group %s (group already bound in tracker)",
			node.Name, pod.Namespace, pod.Name, groupName)
		return nil
	}

	// Fallback: If group is already bound in CRD status, only allow that node
	if group.Status.Phase == v1alpha1.PhaseBound && group.Status.NodeName != "" {
		if node.Name != group.Status.NodeName {
			return framework.NewStatus(framework.UnschedulableAndUnresolvable,
				fmt.Sprintf("group %s is bound to node %s", groupName, group.Status.NodeName))
		}
		klog.V(4).Infof("Node %s passes filter for pod %s/%s with group %s (group already bound in CRD)",
			node.Name, pod.Namespace, pod.Name, groupName)
		return nil
	}

	// Check if node matches NodeSelector
	if group.Spec.NodeSelector != nil {
		for key, value := range group.Spec.NodeSelector {
			if nodeValue, ok := node.Labels[key]; !ok || nodeValue != value {
				return framework.NewStatus(framework.Unschedulable,
					fmt.Sprintf("node %s doesn't match nodeSelector %s=%s", node.Name, key, value))
			}
		}
	}

	// Check if node has sufficient resources for all required device types
	for resourceType, requiredCount := range group.Spec.Resources {
		availableCount := p.deviceTracker.GetAvailableResourceCount(node.Name, resourceType)
		if availableCount < requiredCount {
			return framework.NewStatus(framework.Unschedulable,
				fmt.Sprintf("insufficient %s: need %d, available %d",
					resourceType, requiredCount, availableCount))
		}
	}

	klog.V(4).Infof("Node %s passes filter for pod %s/%s with group %s",
		node.Name, pod.Namespace, pod.Name, groupName)
	return nil
}

// Score ranks nodes based on available device resources
func (p *SharedDeviceGroupPlugin) Score(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) (int64, *framework.Status) {
	groupName, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if !ok {
		return 0, nil
	}

	// Get the device group
	group, err := p.getSharedDeviceGroup(ctx, groupName)
	if err != nil {
		return 0, framework.NewStatus(framework.Error, fmt.Sprintf("failed to get device group: %v", err))
	}

	// If group already bound to this node, give highest score
	if group.Status.Phase == v1alpha1.PhaseBound && group.Status.NodeName == nodeName {
		return framework.MaxNodeScore, nil
	}

	nodeInfo, err := p.handle.SnapshotSharedLister().NodeInfos().Get(nodeName)
	if err != nil {
		return 0, framework.NewStatus(framework.Error, fmt.Sprintf("getting node %q: %v", nodeName, err))
	}

	node := nodeInfo.Node()

	// Calculate score based on available resources
	// Higher score = more available resources (for spread strategy)
	// Or lower score = fewer available resources (for binpack strategy)
	totalAvailable := int64(0)
	totalRequired := int64(0)

	for resourceType, requiredCount := range group.Spec.Resources {
		availableCount := p.deviceTracker.GetAvailableResourceCount(node.Name, resourceType)
		totalAvailable += int64(availableCount)
		totalRequired += int64(requiredCount)
	}

	if totalRequired == 0 {
		return 0, nil
	}

	// Normalize score to 0-100 range
	strategy := group.Spec.SchedulingStrategy
	if strategy == "" {
		strategy = v1alpha1.BinPackStrategy
	}

	var score int64
	if strategy == v1alpha1.SpreadStrategy {
		// Spread: prefer nodes with more available resources
		score = (totalAvailable * framework.MaxNodeScore) / (totalRequired * 10)
	} else {
		// Binpack: prefer nodes with fewer available resources (but enough)
		score = framework.MaxNodeScore - ((totalAvailable-totalRequired)*framework.MaxNodeScore)/(totalRequired*10)
	}

	if score < 0 {
		score = 0
	}
	if score > framework.MaxNodeScore {
		score = framework.MaxNodeScore
	}

	klog.V(4).Infof("Score for node %s, pod %s/%s: %d (strategy: %s, available: %d, required: %d)",
		nodeName, pod.Namespace, pod.Name, score, strategy, totalAvailable, totalRequired)

	return score, nil
}

// ScoreExtensions returns nil as we don't need score normalization
func (p *SharedDeviceGroupPlugin) ScoreExtensions() framework.ScoreExtensions {
	return nil
}

// PreBind allocates devices and injects environment variables before binding
func (p *SharedDeviceGroupPlugin) PreBind(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) *framework.Status {
	groupName, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if !ok {
		return nil
	}

	// Get the device group
	group, err := p.getSharedDeviceGroup(ctx, groupName)
	if err != nil {
		return framework.NewStatus(framework.Error, fmt.Sprintf("failed to get device group: %v", err))
	}

	// Check if group already has devices allocated in the tracker (in-memory, faster than CRD)
	// This prevents race conditions where CRD status hasn't been updated yet by controller
	if existingDevices, existingNode, exists := p.deviceTracker.GetGroupDevices(groupName); exists {
		klog.Infof("Group %s already bound to node %s with devices %v, reusing for pod %s/%s",
			groupName, existingNode, existingDevices, pod.Namespace, pod.Name)

		// Verify the pod is being scheduled to the same node
		if existingNode != nodeName {
			return framework.NewStatus(framework.Error,
				fmt.Sprintf("group %s already bound to node %s, but pod %s/%s is being scheduled to node %s",
					groupName, existingNode, pod.Namespace, pod.Name, nodeName))
		}

		// Store the same device allocation for this pod
		if err := p.storeDeviceAllocation(ctx, pod, existingDevices); err != nil {
			return framework.NewStatus(framework.Error, fmt.Sprintf("failed to store device allocation: %v", err))
		}

		klog.V(4).Infof("PreBind: Reused devices for pod %s/%s in group %s: %v",
			pod.Namespace, pod.Name, groupName, existingDevices)
		return nil
	}

	// Group not yet bound - allocate new devices
	klog.Infof("Group %s not yet bound, allocating new devices on node %s", groupName, nodeName)

	// Select devices for each resource type
	selectedDevices := make(map[string]string)
	allocatedDevices := make(map[string][]int) // Track for rollback

	for resourceType, requiredCount := range group.Spec.Resources {
		devices, err := p.deviceTracker.SelectDevices(nodeName, resourceType, requiredCount)
		if err != nil {
			// Rollback previously allocated devices
			for rt, devs := range allocatedDevices {
				p.deviceTracker.ReleaseDevices(nodeName, rt, devs)
			}
			return framework.NewStatus(framework.Error,
				fmt.Sprintf("failed to select devices for %s: %v", resourceType, err))
		}

		// Convert device IDs to comma-separated string
		deviceStrs := make([]string, len(devices))
		for i, d := range devices {
			deviceStrs[i] = strconv.Itoa(d)
		}
		selectedDevices[resourceType] = strings.Join(deviceStrs, ",")
		allocatedDevices[resourceType] = devices

		// Mark devices as allocated in tracker
		p.deviceTracker.AllocateDevices(nodeName, resourceType, devices)
	}

	// Store selected devices as pod annotation for controller to update group status
	if err := p.storeDeviceAllocation(ctx, pod, selectedDevices); err != nil {
		// Rollback device allocation
		for resourceType, devices := range allocatedDevices {
			p.deviceTracker.ReleaseDevices(nodeName, resourceType, devices)
		}
		return framework.NewStatus(framework.Error, fmt.Sprintf("failed to store device allocation: %v", err))
	}

	// Bind group to node in tracker with device allocation
	p.deviceTracker.BindGroup(groupName, nodeName, selectedDevices)

	klog.Infof("PreBind: Allocated NEW devices for group %s on node %s: %v",
		groupName, nodeName, selectedDevices)

	return nil
}

// Reserve reserves devices for a pod (called during scheduling cycle before PreBind)
// This is a placeholder since actual reservation happens in PreBind
func (p *SharedDeviceGroupPlugin) Reserve(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) *framework.Status {
	// Device reservation actually happens in PreBind because we need to persist annotations
	// This is just to satisfy the ReservePlugin interface
	klog.V(4).Infof("Reserve: Pod %s/%s for node %s", pod.Namespace, pod.Name, nodeName)
	return nil
}

// Unreserve releases devices when a pod fails to bind or is deleted
func (p *SharedDeviceGroupPlugin) Unreserve(ctx context.Context, state *framework.CycleState, pod *v1.Pod, nodeName string) {
	// Get the device group name from pod annotation
	groupName := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if groupName == "" {
		return
	}

	klog.Infof("Unreserve: Cleaning up devices for pod %s/%s, group %s, node %s",
		pod.Namespace, pod.Name, groupName, nodeName)

	// Get the SharedDeviceGroup
	group, err := p.getSharedDeviceGroup(ctx, groupName)
	if err != nil {
		klog.Warningf("Failed to get SharedDeviceGroup %s during Unreserve: %v", groupName, err)
		return
	}

	// Check if pod has device allocation annotation
	selectedDevicesJSON := pod.Annotations[v1alpha1.AnnotationSelectedDevices]
	if selectedDevicesJSON == "" {
		klog.V(4).Infof("Pod %s/%s has no device allocation, skipping Unreserve", pod.Namespace, pod.Name)
		return
	}

	// Parse selected devices
	var selectedDevices map[string]string
	if err := json.Unmarshal([]byte(selectedDevicesJSON), &selectedDevices); err != nil {
		klog.Errorf("Failed to unmarshal selected devices for pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}

	// Release devices from tracker
	for resourceType, deviceIDsStr := range selectedDevices {
		// Parse device IDs
		deviceIDStrs := strings.Split(deviceIDsStr, ",")
		deviceIDs := make([]int, 0, len(deviceIDStrs))
		for _, idStr := range deviceIDStrs {
			id, err := strconv.Atoi(strings.TrimSpace(idStr))
			if err != nil {
				klog.Errorf("Failed to parse device ID %s: %v", idStr, err)
				continue
			}
			deviceIDs = append(deviceIDs, id)
		}

		// Release devices
		p.deviceTracker.ReleaseDevices(nodeName, resourceType, deviceIDs)
		klog.V(4).Infof("Released devices %v of type %s on node %s", deviceIDs, resourceType, nodeName)
	}

	// Unbind group from node if this was the group's bound node
	if group.Status.NodeName == nodeName {
		p.deviceTracker.UnbindGroup(groupName)
		klog.V(4).Infof("Unbound group %s from node %s", groupName, nodeName)
	}

	klog.Infof("Unreserve: Successfully cleaned up devices for pod %s/%s, group %s",
		pod.Namespace, pod.Name, groupName)
}

// storeDeviceAllocation stores device allocation info as pod annotations
// It stores both a JSON annotation (for controller) and individual annotations per resource type (for env vars)
func (p *SharedDeviceGroupPlugin) storeDeviceAllocation(ctx context.Context, pod *v1.Pod, selectedDevices map[string]string) error {
	// Marshal selected devices to JSON
	devicesJSON, err := json.Marshal(selectedDevices)
	if err != nil {
		return fmt.Errorf("failed to marshal selected devices: %v", err)
	}

	// Build patch with JSON annotation AND individual resource type annotations
	annotations := map[string]string{
		v1alpha1.AnnotationSelectedDevices: string(devicesJSON),
	}

	// Add individual annotations for each resource type so Downward API can expose them as env vars
	for resourceType, deviceIDs := range selectedDevices {
		envVarName := getEnvVarName(resourceType)
		// Store with annotation key: deviceshare.io/env.<ENV_VAR_NAME>
		// e.g., deviceshare.io/env.NVIDIA_VISIBLE_DEVICES = "0,1"
		annotationKey := fmt.Sprintf("deviceshare.io/env.%s", envVarName)
		annotations[annotationKey] = deviceIDs
	}

	// Build patch JSON
	annotationsJSON, err := json.Marshal(annotations)
	if err != nil {
		return fmt.Errorf("failed to marshal annotations: %v", err)
	}

	patchData := fmt.Sprintf(`{"metadata":{"annotations":%s}}`, string(annotationsJSON))

	_, err = p.clientset.CoreV1().Pods(pod.Namespace).Patch(
		ctx,
		pod.Name,
		types.StrategicMergePatchType,
		[]byte(patchData),
		metav1.PatchOptions{},
	)
	if err != nil {
		return fmt.Errorf("failed to patch pod annotations: %v", err)
	}

	klog.V(4).Infof("Stored device allocation for pod %s/%s: %s", pod.Namespace, pod.Name, string(devicesJSON))
	return nil
}

// getEnvVarName returns the environment variable name for a resource type
func getEnvVarName(resourceType string) string {
	switch {
	case strings.Contains(resourceType, "nvidia"):
		return "NVIDIA_VISIBLE_DEVICES"
	case strings.Contains(resourceType, "amd"):
		return "AMD_VISIBLE_DEVICES"
	case strings.Contains(resourceType, "huawei"):
		return "ASCEND_VISIBLE_DEVICES"
	default:
		// Generic fallback: convert "vendor.com/device" to "VENDOR_DEVICE_VISIBLE_DEVICES"
		parts := strings.Split(resourceType, "/")
		if len(parts) == 2 {
			vendorDevice := strings.Split(parts[0], ".")
			vendor := vendorDevice[0]
			device := parts[1]
			normalized := strings.ToUpper(vendor + "_" + device)
			return normalized + "_VISIBLE_DEVICES"
		}
		// Fallback for other formats
		normalized := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(resourceType, ".", "_"), "/", "_"))
		return normalized + "_VISIBLE_DEVICES"
	}
}
