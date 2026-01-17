package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/sceneryback/shared-device-group/pkg/apis/deviceshare/v1alpha1"
)

// PodMutator handles pod mutation for SharedDeviceGroup
type PodMutator struct {
	clientset      kubernetes.Interface
	dynamicClient  dynamic.Interface
}

// NewPodMutator creates a new PodMutator
func NewPodMutator(clientset kubernetes.Interface, dynamicClient dynamic.Interface) *PodMutator {
	return &PodMutator{
		clientset:      clientset,
		dynamicClient:  dynamicClient,
	}
}

// Mutate mutates a pod to inject device environment variables using Downward API
func (m *PodMutator) Mutate(ctx context.Context, pod *v1.Pod) error {
	if len(pod.Spec.Containers) == 0 {
		return nil
	}

	// Check if pod uses SharedDeviceGroup
	groupName := pod.Annotations[v1alpha1.AnnotationDeviceGroup]
	if groupName == "" {
		klog.V(5).Infof("Pod %s/%s does not use SharedDeviceGroup, skipping", pod.Namespace, pod.Name)
		return nil
	}

	klog.Infof("Mutating pod %s/%s for SharedDeviceGroup %s", pod.Namespace, pod.Name, groupName)

	// Fetch the SharedDeviceGroup to get resource types using dynamic client
	gvr := schema.GroupVersionResource{
		Group:    "deviceshare.io",
		Version:  "v1alpha1",
		Resource: "shareddevicegroups",
	}

	unstructuredGroup, err := m.dynamicClient.Resource(gvr).Get(ctx, groupName, metav1.GetOptions{})
	if err != nil {
		// Group doesn't exist - allow pod through, scheduler will handle the error
		klog.Warningf("SharedDeviceGroup %s not found, skipping mutation: %v", groupName, err)
		return nil
	}

	// Extract resource types from the group spec
	spec, found, err := unstructured.NestedMap(unstructuredGroup.Object, "spec")
	if err != nil || !found {
		klog.Warningf("Failed to extract spec from SharedDeviceGroup %s, skipping mutation", groupName)
		return nil
	}

	resources, found, err := unstructured.NestedMap(spec, "resources")
	if err != nil || !found {
		klog.Warningf("Failed to extract resources from SharedDeviceGroup %s, skipping mutation", groupName)
		return nil
	}

	// Extract resource types
	resourceTypes := make([]string, 0, len(resources))
	for resourceType := range resources {
		resourceTypes = append(resourceTypes, resourceType)
	}

	// Inject environment variables into all containers
	for i := range pod.Spec.Containers {
		m.injectDeviceEnvVars(&pod.Spec.Containers[i], groupName, resourceTypes)
	}

	klog.Infof("Successfully mutated pod %s/%s with env vars for resource types: %v", pod.Namespace, pod.Name, resourceTypes)
	return nil
}

// injectDeviceEnvVars injects environment variables for each resource type using Downward API
func (m *PodMutator) injectDeviceEnvVars(container *v1.Container, groupName string, resourceTypes []string) {
	// For each resource type, inject the appropriate env var
	// e.g., nvidia.com/gpu → NVIDIA_VISIBLE_DEVICES
	for _, resourceType := range resourceTypes {
		envVarName := getEnvVarName(resourceType)
		annotationKey := fmt.Sprintf("deviceshare.io/env.%s", envVarName)

		envVar := v1.EnvVar{
			Name: envVarName,
			ValueFrom: &v1.EnvVarSource{
				FieldRef: &v1.ObjectFieldSelector{
					FieldPath: fmt.Sprintf("metadata.annotations['%s']", annotationKey),
				},
			},
		}

		// Check if env var already exists
		found := false
		for i, existing := range container.Env {
			if existing.Name == envVar.Name {
				// Only override if it's not already set by the user
				if existing.Value == "" && existing.ValueFrom == nil {
					container.Env[i] = envVar
				}
				found = true
				break
			}
		}

		if !found {
			container.Env = append(container.Env, envVar)
		}

		klog.V(4).Infof("Injected env var %s via Downward API for container %s", envVarName, container.Name)
	}

	// Also add the group name as an env var for convenience
	groupEnvVar := v1.EnvVar{
		Name:  "SHARED_DEVICE_GROUP_NAME",
		Value: groupName,
	}

	found := false
	for i, existing := range container.Env {
		if existing.Name == groupEnvVar.Name {
			container.Env[i] = groupEnvVar
			found = true
			break
		}
	}

	if !found {
		container.Env = append(container.Env, groupEnvVar)
	}
}

// getEnvVarName returns the environment variable name for a resource type
// This mirrors the logic in the scheduler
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

// ServeHTTP handles admission webhook requests
func (m *PodMutator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

	// Decode pod
	var pod v1.Pod
	if err := json.Unmarshal(admissionReview.Request.Object.Raw, &pod); err != nil {
		klog.Errorf("Failed to decode pod: %v", err)
		response.Allowed = false
		response.Result = &metav1.Status{
			Message: fmt.Sprintf("Failed to decode pod: %v", err),
		}
	} else {
		// Mutate the pod
		if err := m.Mutate(r.Context(), &pod); err != nil {
			klog.Errorf("Failed to mutate pod: %v", err)
			response.Allowed = false
			response.Result = &metav1.Status{
				Message: fmt.Sprintf("Failed to mutate pod: %v", err),
			}
		} else {
			// Create patch for containers
			containersJSON, err := json.Marshal(pod.Spec.Containers)
			if err != nil {
				klog.Errorf("Failed to marshal containers: %v", err)
				response.Allowed = false
				response.Result = &metav1.Status{
					Message: fmt.Sprintf("Failed to marshal containers: %v", err),
				}
			} else {
				// Create JSON patch to replace containers
				patch := []byte(fmt.Sprintf(`[{"op":"replace","path":"/spec/containers","value":%s}]`,
					string(containersJSON)))

				patchType := admissionv1.PatchTypeJSONPatch
				response.Allowed = true
				response.Patch = patch
				response.PatchType = &patchType
			}
		}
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
