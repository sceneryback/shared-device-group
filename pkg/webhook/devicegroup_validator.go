package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/sceneryback/shared-device-group/pkg/apis/deviceshare/v1alpha1"
)

// DeviceGroupValidator validates SharedDeviceGroup operations
type DeviceGroupValidator struct {
	clientset     kubernetes.Interface
	dynamicClient dynamic.Interface
}

// NewDeviceGroupValidator creates a new DeviceGroupValidator
func NewDeviceGroupValidator(clientset kubernetes.Interface, dynamicClient dynamic.Interface) *DeviceGroupValidator {
	return &DeviceGroupValidator{
		clientset:     clientset,
		dynamicClient: dynamicClient,
	}
}

// ValidateDelete validates SharedDeviceGroup DELETE operations
func (v *DeviceGroupValidator) ValidateDelete(ctx context.Context, groupName string) error {
	// List all pods that reference this device group
	pods, err := v.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list pods: %v", err)
	}

	// Check if any pods are using this device group
	usingPods := make([]string, 0)
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			// Pod is already being deleted, skip
			continue
		}

		if podGroupName, ok := pod.Annotations[v1alpha1.AnnotationDeviceGroup]; ok && podGroupName == groupName {
			usingPods = append(usingPods, fmt.Sprintf("%s/%s", pod.Namespace, pod.Name))
		}
	}

	if len(usingPods) > 0 {
		return fmt.Errorf("cannot delete SharedDeviceGroup %s: %d pod(s) are still using it: %v. Please delete the pods first",
			groupName, len(usingPods), usingPods)
	}

	klog.Infof("Validation passed: SharedDeviceGroup %s can be deleted (no pods using it)", groupName)
	return nil
}

// ValidateCreateOrUpdate validates SharedDeviceGroup CREATE/UPDATE operations
func (v *DeviceGroupValidator) ValidateCreateOrUpdate(ctx context.Context, groupName string, resources map[string]interface{}) error {
	if len(resources) == 0 {
		return fmt.Errorf("SharedDeviceGroup %s must specify at least one resource type in spec.resources", groupName)
	}

	// Get all nodes to check allocatable resources
	nodes, err := v.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", v1alpha1.LabelNodeMode, v1alpha1.LabelNodeModeShared),
	})
	if err != nil {
		return fmt.Errorf("failed to list nodes: %v", err)
	}

	if len(nodes.Items) == 0 {
		klog.Warningf("No nodes with label %s=%s found, skipping max resource validation",
			v1alpha1.LabelNodeMode, v1alpha1.LabelNodeModeShared)
		// Still validate minimum count
		for resourceType, countValue := range resources {
			count, err := getIntValue(countValue)
			if err != nil {
				return fmt.Errorf("invalid count for resource type %s: %v", resourceType, err)
			}
			if count < 1 {
				return fmt.Errorf("resource count for %s must be at least 1, got %d", resourceType, count)
			}
		}
		return nil
	}

	// Build a map of max allocatable resources across all nodes
	maxAllocatable := make(map[string]int64)
	for _, node := range nodes.Items {
		for resourceName, quantity := range node.Status.Allocatable {
			resourceType := string(resourceName)
			value := quantity.Value()
			if existing, ok := maxAllocatable[resourceType]; !ok || value > existing {
				maxAllocatable[resourceType] = value
			}
		}
	}

	// Validate each resource in the device group
	for resourceType, countValue := range resources {
		count, err := getIntValue(countValue)
		if err != nil {
			return fmt.Errorf("invalid count for resource type %s: %v", resourceType, err)
		}

		// Check minimum count
		if count < 1 {
			return fmt.Errorf("resource count for %s must be at least 1, got %d", resourceType, count)
		}

		// Check maximum count against node allocatable
		maxAvailable, found := maxAllocatable[resourceType]
		if !found {
			return fmt.Errorf("resource type %s not found in any node's allocatable resources. Available types: %v",
				resourceType, getAvailableResourceTypes(maxAllocatable))
		}

		if int64(count) > maxAvailable {
			return fmt.Errorf("resource count for %s (%d) exceeds maximum allocatable on any node (%d). "+
				"SharedDeviceGroup requests more devices than available on any single node",
				resourceType, count, maxAvailable)
		}
	}

	klog.Infof("Validation passed: SharedDeviceGroup %s resource counts are valid", groupName)
	return nil
}

// getIntValue extracts integer value from interface (handles both int and int64)
func getIntValue(value interface{}) (int, error) {
	switch v := value.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		return int(v), nil
	case string:
		return strconv.Atoi(v)
	default:
		return 0, fmt.Errorf("unexpected type %T", value)
	}
}

// getAvailableResourceTypes returns a list of available resource types for error messages
func getAvailableResourceTypes(allocatable map[string]int64) []string {
	types := make([]string, 0, len(allocatable))
	for resourceType := range allocatable {
		// Only include device-like resources (skip CPU, memory, etc.)
		if strings.Contains(resourceType, ".") || strings.Contains(resourceType, "/") {
			types = append(types, resourceType)
		}
	}
	return types
}

// ServeHTTP handles validation webhook requests
func (v *DeviceGroupValidator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var admissionReview admissionv1.AdmissionReview
	if err := json.NewDecoder(r.Body).Decode(&admissionReview); err != nil {
		klog.Errorf("Failed to decode admission review: %v", err)
		http.Error(w, fmt.Sprintf("Failed to decode request: %v", err), http.StatusBadRequest)
		return
	}

	if admissionReview.Request == nil {
		http.Error(w, "Admission review request is nil", http.StatusBadRequest)
		return
	}

	// Create response
	response := &admissionv1.AdmissionResponse{
		UID: admissionReview.Request.UID,
	}

	// Get the device group name from the request
	groupName := admissionReview.Request.Name

	// Route based on operation type
	switch admissionReview.Request.Operation {
	case admissionv1.Delete:
		// Validate deletion
		if err := v.ValidateDelete(r.Context(), groupName); err != nil {
			klog.Warningf("Validation failed for SharedDeviceGroup %s deletion: %v", groupName, err)
			response.Allowed = false
			response.Result = &metav1.Status{
				Status:  "Failure",
				Message: err.Error(),
				Reason:  metav1.StatusReasonForbidden,
				Code:    403,
			}
		} else {
			response.Allowed = true
			klog.Infof("Allowing deletion of SharedDeviceGroup %s", groupName)
		}

	case admissionv1.Create, admissionv1.Update:
		// Decode the SharedDeviceGroup object
		var unstructuredObj unstructured.Unstructured
		if err := json.Unmarshal(admissionReview.Request.Object.Raw, &unstructuredObj); err != nil {
			klog.Errorf("Failed to decode SharedDeviceGroup: %v", err)
			response.Allowed = false
			response.Result = &metav1.Status{
				Status:  "Failure",
				Message: fmt.Sprintf("Failed to decode SharedDeviceGroup: %v", err),
				Code:    400,
			}
		} else {
			// Extract spec.resources
			spec, found, err := unstructured.NestedMap(unstructuredObj.Object, "spec")
			if err != nil || !found {
				response.Allowed = false
				response.Result = &metav1.Status{
					Status:  "Failure",
					Message: "SharedDeviceGroup must have a spec field",
					Code:    400,
				}
			} else {
				resources, found, err := unstructured.NestedMap(spec, "resources")
				if err != nil || !found {
					response.Allowed = false
					response.Result = &metav1.Status{
						Status:  "Failure",
						Message: "SharedDeviceGroup spec must have a resources field",
						Code:    400,
					}
				} else {
					// Validate resource counts
					if err := v.ValidateCreateOrUpdate(r.Context(), groupName, resources); err != nil {
						klog.Warningf("Validation failed for SharedDeviceGroup %s %s: %v",
							groupName, admissionReview.Request.Operation, err)
						response.Allowed = false
						response.Result = &metav1.Status{
							Status:  "Failure",
							Message: err.Error(),
							Reason:  metav1.StatusReasonInvalid,
							Code:    422,
						}
					} else {
						response.Allowed = true
						klog.Infof("Allowing %s of SharedDeviceGroup %s",
							admissionReview.Request.Operation, groupName)
					}
				}
			}
		}

	default:
		// Allow other operations
		response.Allowed = true
		klog.V(4).Infof("Allowing operation %s for SharedDeviceGroup %s",
			admissionReview.Request.Operation, groupName)
	}

	// Send response
	admissionReview.Response = response
	respBytes, err := json.Marshal(admissionReview)
	if err != nil {
		klog.Errorf("Failed to marshal admission response: %v", err)
		http.Error(w, fmt.Sprintf("Failed to marshal response: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(respBytes); err != nil {
		klog.Errorf("Failed to write response: %v", err)
	}
}
