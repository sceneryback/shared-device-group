package main

import (
	"flag"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"

	"github.com/sceneryback/shared-device-group/pkg/controller"
)

func main() {
	var kubeconfig string
	var master string
	var workers int

	flag.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	flag.StringVar(&master, "master", "", "Master URL")
	flag.IntVar(&workers, "workers", 4, "Number of worker threads")
	flag.Parse()

	logs.InitLogs()
	defer logs.FlushLogs()

	klog.Info("Starting SharedDeviceGroup Controller")

	// Build config
	config, err := buildConfig(kubeconfig, master)
	if err != nil {
		klog.Fatalf("Failed to build config: %v", err)
	}

	// Create clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Fatalf("Failed to create clientset: %v", err)
	}

	// Create dynamic client
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		klog.Fatalf("Failed to create dynamic client: %v", err)
	}

	// Create controller
	ctrl := controller.NewController(clientset, dynamicClient)

	// Setup signal handler
	stopCh := setupSignalHandler()

	// Run controller
	if err := ctrl.Run(workers, stopCh); err != nil {
		klog.Fatalf("Error running controller: %v", err)
	}
}

func buildConfig(kubeconfig, master string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags(master, kubeconfig)
	}
	return rest.InClusterConfig()
}

func setupSignalHandler() <-chan struct{} {
	stop := make(chan struct{})
	c := make(chan os.Signal, 2)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		close(stop)
		<-c
		os.Exit(1) // Second signal. Exit directly.
	}()
	return stop
}
