package main

import (
	"os"

	"k8s.io/component-base/cli"
	_ "k8s.io/component-base/logs/json/register"
	"k8s.io/kubernetes/cmd/kube-scheduler/app"

	"github.com/sceneryback/shared-device-group/pkg/scheduler"
)

func main() {
	command := app.NewSchedulerCommand(
		app.WithPlugin(scheduler.PluginName, scheduler.New),
	)

	code := cli.Run(command)
	os.Exit(code)
}
