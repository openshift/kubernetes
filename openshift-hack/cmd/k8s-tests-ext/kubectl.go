package main

import (
	"fmt"
	"os"
	"path/filepath"

	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/component-base/cli"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	kubectlcmd "k8s.io/kubectl/pkg/cmd"
	kubectlutil "k8s.io/kubectl/pkg/cmd/util"
)

func invokedAsKubectl() bool {
	return filepath.Base(os.Args[0]) == "kubectl"
}

func runKubectl() {
	// Framework init installs a Ginkgo logger before main. Use klog's
	// default stderr logging in kubectl mode so stdout stays parseable.
	klog.ClearLogger()
	logs.GlogSetter(kubectlcmd.GetLogVerbosity(os.Args)) // nolint:errcheck
	if err := cli.RunNoErrOutput(kubectlcmd.NewDefaultKubectlCommand()); err != nil {
		kubectlutil.CheckErr(err)
	}
}

func newKubectlLink() (path string, cleanup func(), err error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("find extension executable: %w", err)
	}
	dir, err := os.MkdirTemp("", "k8s-tests-ext-kubectl-")
	if err != nil {
		return "", nil, fmt.Errorf("create private kubectl directory: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "kubectl")
	if err := os.Symlink(exe, path); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("link extension as kubectl: %w", err)
	}
	return path, cleanup, nil
}
