package devicetracker

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"
)

// DeviceTracker tracks device allocation across nodes
type DeviceTracker struct {
	// nodeDevices maps nodeName -> resourceType -> list of device IDs
	nodeDevices map[string]map[string][]int
	// allocatedDevices maps nodeName -> resourceType -> list of allocated device IDs
	allocatedDevices map[string]map[string][]int
	// groupBindings maps groupName -> nodeName
	groupBindings map[string]string
	// groupDevices maps groupName -> resourceType -> comma-separated device IDs (e.g., "0,1")
	// This stores which devices are allocated to each group
	groupDevices map[string]map[string]string
	mu           sync.RWMutex
}

// NewDeviceTracker creates a new DeviceTracker
func NewDeviceTracker() *DeviceTracker {
	return &DeviceTracker{
		nodeDevices:      make(map[string]map[string][]int),
		allocatedDevices: make(map[string]map[string][]int),
		groupBindings:    make(map[string]string),
		groupDevices:     make(map[string]map[string]string),
	}
}

// UpdateNodeDevices updates the available devices for a node
func (dt *DeviceTracker) UpdateNodeDevices(node *v1.Node) {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	nodeName := node.Name
	if dt.nodeDevices[nodeName] == nil {
		dt.nodeDevices[nodeName] = make(map[string][]int)
	}
	if dt.allocatedDevices[nodeName] == nil {
		dt.allocatedDevices[nodeName] = make(map[string][]int)
	}

	// Scan node capacity for known device types
	resourceTypes := []string{
		"nvidia.com/gpu",
		"amd.com/gpu",
		"huawei.com/Ascend910",
		"huawei.com/Ascend310",
	}

	for _, resourceType := range resourceTypes {
		if qty, ok := node.Status.Capacity[v1.ResourceName(resourceType)]; ok {
			count, _ := qty.AsInt64()
			if count > 0 {
				devices := make([]int, int(count))
				for i := 0; i < int(count); i++ {
					devices[i] = i
				}
				dt.nodeDevices[nodeName][resourceType] = devices
				klog.V(4).Infof("Node %s has %d devices of type %s", nodeName, count, resourceType)
			}
		}
	}
}

// GetAvailableDevices returns available devices for a resource type on a node
func (dt *DeviceTracker) GetAvailableDevices(nodeName, resourceType string) []int {
	dt.mu.RLock()
	defer dt.mu.RUnlock()

	allDevices := dt.nodeDevices[nodeName][resourceType]
	allocated := dt.allocatedDevices[nodeName][resourceType]

	// Calculate available = all - allocated
	allocatedSet := make(map[int]bool)
	for _, d := range allocated {
		allocatedSet[d] = true
	}

	available := make([]int, 0)
	for _, d := range allDevices {
		if !allocatedSet[d] {
			available = append(available, d)
		}
	}

	return available
}

// SelectDevices selects devices from lower index
func (dt *DeviceTracker) SelectDevices(nodeName, resourceType string, count int) ([]int, error) {
	available := dt.GetAvailableDevices(nodeName, resourceType)

	if len(available) < count {
		return nil, fmt.Errorf("insufficient devices: need %d, available %d", count, len(available))
	}

	// Select first N devices from lower index
	selected := available[:count]

	return selected, nil
}

// AllocateDevices marks devices as allocated
func (dt *DeviceTracker) AllocateDevices(nodeName, resourceType string, devices []int) {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	if dt.allocatedDevices[nodeName] == nil {
		dt.allocatedDevices[nodeName] = make(map[string][]int)
	}

	dt.allocatedDevices[nodeName][resourceType] = append(
		dt.allocatedDevices[nodeName][resourceType],
		devices...,
	)

	// Sort for consistent ordering
	sort.Ints(dt.allocatedDevices[nodeName][resourceType])

	klog.V(4).Infof("Allocated devices on node %s, resource %s: %v", nodeName, resourceType, devices)
}

// ReleaseDevices marks devices as available
func (dt *DeviceTracker) ReleaseDevices(nodeName, resourceType string, devices []int) {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	allocated := dt.allocatedDevices[nodeName][resourceType]
	releaseSet := make(map[int]bool)
	for _, d := range devices {
		releaseSet[d] = true
	}

	// Remove released devices from allocated list
	newAllocated := make([]int, 0)
	for _, d := range allocated {
		if !releaseSet[d] {
			newAllocated = append(newAllocated, d)
		}
	}

	dt.allocatedDevices[nodeName][resourceType] = newAllocated
	klog.V(4).Infof("Released devices on node %s, resource %s: %v", nodeName, resourceType, devices)
}

// BindGroup binds a group to a specific node and stores device allocation
func (dt *DeviceTracker) BindGroup(groupName, nodeName string, selectedDevices map[string]string) {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	dt.groupBindings[groupName] = nodeName
	dt.groupDevices[groupName] = selectedDevices
	klog.V(4).Infof("Bound group %s to node %s with devices %v", groupName, nodeName, selectedDevices)
}

// GetGroupBinding returns the node binding for a group
func (dt *DeviceTracker) GetGroupBinding(groupName string) (string, bool) {
	dt.mu.RLock()
	defer dt.mu.RUnlock()

	nodeName, exists := dt.groupBindings[groupName]
	return nodeName, exists
}

// GetGroupDevices returns the device allocation for a group
// Returns (devices, nodeName, exists)
func (dt *DeviceTracker) GetGroupDevices(groupName string) (map[string]string, string, bool) {
	dt.mu.RLock()
	defer dt.mu.RUnlock()

	devices, exists := dt.groupDevices[groupName]
	if !exists {
		return nil, "", false
	}

	nodeName, nodeExists := dt.groupBindings[groupName]
	if !nodeExists {
		klog.Warningf("Group %s has devices but no node binding", groupName)
		return devices, "", true
	}

	return devices, nodeName, true
}

// UnbindGroup removes a group binding and device allocation
func (dt *DeviceTracker) UnbindGroup(groupName string) {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	// Get the node and devices allocated to this group
	nodeName, nodeExists := dt.groupBindings[groupName]
	if nodeExists {
		// Release devices allocated to this group
		if groupDevs, ok := dt.groupDevices[groupName]; ok {
			for resourceType, devicesStr := range groupDevs {
				// Parse device IDs from comma-separated string
				if devicesStr != "" {
					deviceIDs := []int{}
					for _, idStr := range strings.Split(devicesStr, ",") {
						if id, err := strconv.Atoi(strings.TrimSpace(idStr)); err == nil {
							deviceIDs = append(deviceIDs, id)
						}
					}
					// Remove these devices from allocatedDevices
					if len(deviceIDs) > 0 {
						allocated := dt.allocatedDevices[nodeName][resourceType]
						newAllocated := []int{}
						for _, allocID := range allocated {
							found := false
							for _, releaseID := range deviceIDs {
								if allocID == releaseID {
									found = true
									break
								}
							}
							if !found {
								newAllocated = append(newAllocated, allocID)
							}
						}
						dt.allocatedDevices[nodeName][resourceType] = newAllocated
						klog.Infof("Released devices %v on node %s for group %s", deviceIDs, nodeName, groupName)
					}
				}
			}
		}
	}

	delete(dt.groupBindings, groupName)
	delete(dt.groupDevices, groupName)
	klog.Infof("Unbound group %s from node %s", groupName, nodeName)
}

// GetNodeResourceCount returns total device count for a resource type
func (dt *DeviceTracker) GetNodeResourceCount(nodeName, resourceType string) int {
	dt.mu.RLock()
	defer dt.mu.RUnlock()

	return len(dt.nodeDevices[nodeName][resourceType])
}

// GetAvailableResourceCount returns available device count for a resource type
func (dt *DeviceTracker) GetAvailableResourceCount(nodeName, resourceType string) int {
	return len(dt.GetAvailableDevices(nodeName, resourceType))
}

// RestoreStateFromPods rebuilds the device tracker state from existing running pods
// This is called during scheduler initialization to recover from restarts
func (dt *DeviceTracker) RestoreStateFromPods(pods []interface{}) error {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	klog.Infof("Restoring device tracker state from %d pods", len(pods))

	for _, obj := range pods {
		pod, ok := obj.(*v1.Pod)
		if !ok {
			continue
		}

		// Skip pods that are not running or succeeded
		if pod.Status.Phase != v1.PodRunning && pod.Status.Phase != v1.PodSucceeded {
			continue
		}

		// Check if pod has device group annotation
		groupName := pod.Annotations["deviceshare.io/group"]
		if groupName == "" {
			continue
		}

		// Check if pod has device allocation annotation
		selectedDevicesJSON := pod.Annotations["deviceshare.io/selected-devices"]
		if selectedDevicesJSON == "" {
			continue
		}

		// Parse selected devices
		var selectedDevices map[string]string
		if err := json.Unmarshal([]byte(selectedDevicesJSON), &selectedDevices); err != nil {
			klog.Warningf("Failed to unmarshal selected devices for pod %s/%s: %v", pod.Namespace, pod.Name, err)
			continue
		}

		nodeName := pod.Spec.NodeName
		if nodeName == "" {
			continue
		}

		// Restore group binding and device allocation
		if _, exists := dt.groupBindings[groupName]; !exists {
			// First pod of this group - restore the binding
			dt.groupBindings[groupName] = nodeName
			dt.groupDevices[groupName] = selectedDevices
			klog.Infof("Restored group binding: %s -> node %s with devices %v", groupName, nodeName, selectedDevices)
		}

		// Restore allocated devices for this node
		if dt.allocatedDevices[nodeName] == nil {
			dt.allocatedDevices[nodeName] = make(map[string][]int)
		}

		for resourceType, deviceIDsStr := range selectedDevices {
			// Parse device IDs
			deviceIDStrs := strings.Split(deviceIDsStr, ",")
			deviceIDs := make([]int, 0, len(deviceIDStrs))
			for _, idStr := range deviceIDStrs {
				id, err := strconv.Atoi(strings.TrimSpace(idStr))
				if err != nil {
					klog.Warningf("Failed to parse device ID %s for pod %s/%s: %v", idStr, pod.Namespace, pod.Name, err)
					continue
				}
				deviceIDs = append(deviceIDs, id)
			}

			// Add to allocated devices (avoiding duplicates)
			existingAllocated := dt.allocatedDevices[nodeName][resourceType]
			allocatedSet := make(map[int]bool)
			for _, d := range existingAllocated {
				allocatedSet[d] = true
			}

			for _, d := range deviceIDs {
				if !allocatedSet[d] {
					dt.allocatedDevices[nodeName][resourceType] = append(dt.allocatedDevices[nodeName][resourceType], d)
					allocatedSet[d] = true
				}
			}
		}

		klog.V(4).Infof("Restored device allocation from pod %s/%s: group=%s, devices=%v",
			pod.Namespace, pod.Name, groupName, selectedDevices)
	}

	klog.Infof("Device tracker state restoration complete. Groups: %d, Nodes with allocations: %d",
		len(dt.groupBindings), len(dt.allocatedDevices))

	return nil
}
