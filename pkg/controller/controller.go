package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	klog "k8s.io/klog/v2"

	"github.com/sceneryback/shared-device-group/pkg/apis/deviceshare/v1alpha1"
)

// Controller watches pods and updates SharedDeviceGroup status
type Controller struct {
	clientset       kubernetes.Interface
	dynamicClient   dynamic.Interface
	podInformer     cache.SharedIndexInformer
	workqueue       workqueue.RateLimitingInterface
	informerFactory informers.SharedInformerFactory
}

// NewController creates a new controller
func NewController(clientset kubernetes.Interface, dynamicClient dynamic.Interface) *Controller {
	informerFactory := informers.NewSharedInformerFactory(clientset, 10*time.Minute)

	podInformer := informerFactory.Core().V1().Pods().Informer()

	controller := &Controller{
		clientset:       clientset,
		dynamicClient:   dynamicClient,
		podInformer:     podInformer,
		workqueue:       workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()),
		informerFactory: informerFactory,
	}

	// Add event handlers
	podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: controller.enqueuePod,
		UpdateFunc: func(old, new interface{}) {
			controller.enqueuePod(new)
		},
		DeleteFunc: controller.enqueuePod,
	})

	return controller
}

// Run starts the controller
func (c *Controller) Run(workers int, stopCh <-chan struct{}) error {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	klog.Info("Starting SharedDeviceGroup controller")

	// Start informer factory
	c.informerFactory.Start(stopCh)

	// Wait for cache sync
	klog.Info("Waiting for informer caches to sync")
	if ok := cache.WaitForCacheSync(stopCh, c.podInformer.HasSynced); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}

	klog.Info("Starting workers")
	for i := 0; i < workers; i++ {
		go wait.Until(c.runWorker, time.Second, stopCh)
	}

	klog.Info("Started workers")
	<-stopCh
	klog.Info("Shutting down workers")

	return nil
}

// enqueuePod enqueues a pod for processing
func (c *Controller) enqueuePod(obj interface{}) {
	pod := obj.(*v1.Pod)

	// Only process pods with device group annotation
	if _, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]; !ok {
		return
	}

	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}

	c.workqueue.Add(key)
}

// runWorker processes items from the workqueue
func (c *Controller) runWorker() {
	for c.processNextWorkItem() {
	}
}

// processNextWorkItem processes a single work item
func (c *Controller) processNextWorkItem() bool {
	obj, shutdown := c.workqueue.Get()
	if shutdown {
		return false
	}

	err := func(obj interface{}) error {
		defer c.workqueue.Done(obj)

		key, ok := obj.(string)
		if !ok {
			c.workqueue.Forget(obj)
			utilruntime.HandleError(fmt.Errorf("expected string in workqueue but got %#v", obj))
			return nil
		}

		if err := c.syncHandler(key); err != nil {
			c.workqueue.AddRateLimited(key)
			return fmt.Errorf("error syncing '%s': %s, requeuing", key, err.Error())
		}

		c.workqueue.Forget(obj)
		klog.V(4).Infof("Successfully synced '%s'", key)
		return nil
	}(obj)

	if err != nil {
		utilruntime.HandleError(err)
		return true
	}

	return true
}

// syncHandler processes a pod
func (c *Controller) syncHandler(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	// Get the pod
	pod, err := c.clientset.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			klog.V(4).Infof("Pod %s in work queue no longer exists", key)
			return nil
		}
		return err
	}

	return c.processPod(pod)
}

// processPod processes a single pod and updates SharedDeviceGroup status
func (c *Controller) processPod(pod *v1.Pod) error {
	groupName, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if !ok {
		return nil
	}

	// Get the SharedDeviceGroup
	group, err := c.getSharedDeviceGroup(groupName)
	if err != nil {
		return fmt.Errorf("failed to get SharedDeviceGroup %s: %v", groupName, err)
	}

	// Check if pod has been scheduled and has device allocation
	selectedDevicesJSON, hasAllocation := pod.Annotations[v1alpha1.AnnotationSelectedDevices]

	// If pod is scheduled with allocation, update group status to bound
	if pod.Spec.NodeName != "" && hasAllocation {
		return c.updateGroupStatusBound(pod, group, selectedDevicesJSON)
	}

	// If pod is being deleted, remove from allocated pods list
	if pod.DeletionTimestamp != nil {
		return c.removePodFromGroup(pod, group)
	}

	klog.V(4).Infof("Pod %s/%s not yet scheduled or missing allocation, skipping", pod.Namespace, pod.Name)
	return nil
}

// updateGroupStatusBound updates the SharedDeviceGroup status to Bound
func (c *Controller) updateGroupStatusBound(pod *v1.Pod, group *v1alpha1.SharedDeviceGroup, selectedDevicesJSON string) error {
	podKey := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)

	// Check if group already bound to this node
	if group.Status.Phase == v1alpha1.PhaseBound && group.Status.NodeName == pod.Spec.NodeName {
		// Check if pod already in allocated list
		for _, allocatedPod := range group.Status.AllocatedPods {
			if allocatedPod == podKey {
				klog.V(4).Infof("Pod %s already in group %s allocated list", podKey, group.Name)
				return nil
			}
		}
		// Add pod to allocated list
		return c.addPodToGroup(pod, group)
	}

	// Parse selected devices from pod annotation
	var selectedDevices map[string]string
	if err := json.Unmarshal([]byte(selectedDevicesJSON), &selectedDevices); err != nil {
		return fmt.Errorf("failed to unmarshal selected devices: %v", err)
	}

	// Update group status
	group.Status.Phase = v1alpha1.PhaseBound
	group.Status.NodeName = pod.Spec.NodeName
	group.Status.SelectedDevices = selectedDevices

	// Add pod to allocated list if not already present
	podAlreadyAllocated := false
	for _, allocatedPod := range group.Status.AllocatedPods {
		if allocatedPod == podKey {
			podAlreadyAllocated = true
			break
		}
	}
	if !podAlreadyAllocated {
		group.Status.AllocatedPods = append(group.Status.AllocatedPods, podKey)
	}

	group.Status.LastUpdateTime = metav1.Now()

	// Update or append condition
	condition := metav1.Condition{
		Type:               v1alpha1.ConditionTypeScheduled,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             "DevicesAllocated",
		Message:            fmt.Sprintf("Devices allocated on node %s", pod.Spec.NodeName),
	}

	// Update existing condition or append new one
	conditionUpdated := false
	for i := range group.Status.Conditions {
		if group.Status.Conditions[i].Type == v1alpha1.ConditionTypeScheduled {
			group.Status.Conditions[i] = condition
			conditionUpdated = true
			break
		}
	}
	if !conditionUpdated {
		group.Status.Conditions = append(group.Status.Conditions, condition)
	}

	// Update via dynamic client
	if err := c.updateSharedDeviceGroupStatus(group); err != nil {
		return fmt.Errorf("failed to update group status: %v", err)
	}

	klog.Infof("Updated SharedDeviceGroup %s status: bound to node %s with devices %v, pod %s added",
		group.Name, pod.Spec.NodeName, selectedDevices, podKey)

	return nil
}

// addPodToGroup adds a pod to the group's allocated pods list
func (c *Controller) addPodToGroup(pod *v1.Pod, group *v1alpha1.SharedDeviceGroup) error {
	podKey := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)

	// Add pod to allocated list
	group.Status.AllocatedPods = append(group.Status.AllocatedPods, podKey)
	group.Status.LastUpdateTime = metav1.Now()

	// Update via dynamic client
	if err := c.updateSharedDeviceGroupStatus(group); err != nil {
		return fmt.Errorf("failed to add pod to group: %v", err)
	}

	klog.Infof("Added pod %s to SharedDeviceGroup %s allocated list", podKey, group.Name)
	return nil
}

// removePodFromGroup removes a pod from the group's allocated pods list
func (c *Controller) removePodFromGroup(pod *v1.Pod, group *v1alpha1.SharedDeviceGroup) error {
	podKey := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)

	// Remove pod from allocated list
	updatedPods := make([]string, 0, len(group.Status.AllocatedPods))
	found := false
	for _, allocatedPod := range group.Status.AllocatedPods {
		if allocatedPod != podKey {
			updatedPods = append(updatedPods, allocatedPod)
		} else {
			found = true
		}
	}

	if !found {
		klog.V(4).Infof("Pod %s not found in group %s allocated list", podKey, group.Name)
		return nil
	}

	group.Status.AllocatedPods = updatedPods
	group.Status.LastUpdateTime = metav1.Now()

	// If no more pods, optionally transition to Pending
	// (Keep it Bound so devices remain reserved for the next pod in the group)

	// Update via dynamic client
	if err := c.updateSharedDeviceGroupStatus(group); err != nil {
		return fmt.Errorf("failed to remove pod from group: %v", err)
	}

	klog.Infof("Removed pod %s from SharedDeviceGroup %s allocated list", podKey, group.Name)
	return nil
}

// getSharedDeviceGroup fetches a SharedDeviceGroup from the API server
func (c *Controller) getSharedDeviceGroup(name string) (*v1alpha1.SharedDeviceGroup, error) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("shareddevicegroups")
	unstructuredGroup, err := c.dynamicClient.Resource(gvr).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	group := &v1alpha1.SharedDeviceGroup{}
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredGroup.Object, group)
	if err != nil {
		return nil, fmt.Errorf("failed to convert SharedDeviceGroup: %v", err)
	}

	return group, nil
}

// updateSharedDeviceGroupStatus updates the SharedDeviceGroup status via dynamic client
func (c *Controller) updateSharedDeviceGroupStatus(group *v1alpha1.SharedDeviceGroup) error {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("shareddevicegroups")

	// Marshal status to JSON for patch
	statusJSON, err := json.Marshal(group.Status)
	if err != nil {
		return fmt.Errorf("failed to marshal status: %v", err)
	}

	// Patch status subresource
	patchData := fmt.Sprintf(`{"status":%s}`, string(statusJSON))
	_, err = c.dynamicClient.Resource(gvr).Patch(
		context.TODO(),
		group.Name,
		types.MergePatchType,
		[]byte(patchData),
		metav1.PatchOptions{},
		"status",
	)
	if err != nil {
		return fmt.Errorf("failed to patch status: %v", err)
	}

	return nil
}
