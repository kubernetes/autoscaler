/*
Copyright 2024 The Kubernetes Authors.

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

// Package flags - common code for flags of all 3 VPA components

package common

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
)

// CommonFlags contains flag definitions common to all VPA components
type CommonFlags struct {
	KubeConfig                 string
	KubeApiQps                 float64
	KubeApiBurst               float64
	EnableProfiling            bool
	VpaObjectNamespace         string
	IgnoredVpaObjectNamespaces string
}

// DefaultCommonConfig returns the default values for common flags
func DefaultCommonConfig() *CommonFlags {
	return &CommonFlags{
		KubeConfig:                 "",
		KubeApiQps:                 50.0,
		KubeApiBurst:               100.0,
		EnableProfiling:            false,
		VpaObjectNamespace:         corev1.NamespaceAll,
		IgnoredVpaObjectNamespaces: "",
	}
}

// InitCommonFlags initializes the common flags
func InitCommonFlags() *CommonFlags {
	cf := DefaultCommonConfig()
	flag.StringVar(&cf.KubeConfig, "kubeconfig", cf.KubeConfig, "Path to a kubeconfig. Only required if out-of-cluster.")
	flag.Float64Var(&cf.KubeApiQps, "kube-api-qps", cf.KubeApiQps, "QPS limit when making requests to Kubernetes apiserver")
	flag.Float64Var(&cf.KubeApiBurst, "kube-api-burst", cf.KubeApiBurst, "QPS burst limit when making requests to Kubernetes apiserver")
	flag.BoolVar(&cf.EnableProfiling, "profiling", cf.EnableProfiling, "Enable the debug/pprof endpoint")
	flag.StringVar(&cf.VpaObjectNamespace, "vpa-object-namespace", cf.VpaObjectNamespace, "Comma-separated list of namespaces to search for VPA objects and watch pods in. Leave empty to include all namespaces. If provided, the garbage collector will only clean these namespaces.")
	flag.StringVar(&cf.IgnoredVpaObjectNamespaces, "ignored-vpa-object-namespaces", cf.IgnoredVpaObjectNamespaces, "A comma-separated list of namespaces to ignore when searching for VPA objects. Leave empty to avoid ignoring any namespaces. These namespaces will not be cleaned by the garbage collector.")
	return cf
}

// IgnoredNamespaces returns the list of namespaces to ignore when searching for
// VPA objects. Returns an empty list if no namespaces are to be ignored.
func (cf *CommonFlags) IgnoredNamespaces() []string {
	var namespaces []string
	for ns := range strings.SplitSeq(cf.IgnoredVpaObjectNamespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces
}

// ParseVpaObjectNamespaces parses a comma-separated list of namespaces. It
// returns the valid, de-duplicated entries in input order, and an error that
// describes every rejected entry. An empty value returns the one-entry list
// containing corev1.NamespaceAll.
func ParseVpaObjectNamespaces(value string) ([]string, error) {
	if value == "" {
		return []string{corev1.NamespaceAll}, nil
	}
	var namespaces []string
	var errs []error
	seen := map[string]bool{}
	for ns := range strings.SplitSeq(value, ",") {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			errs = append(errs, errors.New("empty namespace entry"))
			continue
		}
		if msgs := validation.IsDNS1123Label(ns); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid namespace %q: %s", ns, strings.Join(msgs, "; ")))
			continue
		}
		if seen[ns] {
			errs = append(errs, fmt.Errorf("duplicate namespace %q", ns))
			continue
		}
		seen[ns] = true
		namespaces = append(namespaces, ns)
	}
	return namespaces, errors.Join(errs...)
}

// AllNamespaces reports whether namespaces selects all namespaces. That is the
// case for an empty list and for the one-entry list containing
// corev1.NamespaceAll.
func AllNamespaces(namespaces []string) bool {
	return len(namespaces) == 0 || (len(namespaces) == 1 && namespaces[0] == corev1.NamespaceAll)
}

// VpaObjectNamespaces returns the namespaces to search for VPA objects. Invalid
// entries are logged and dropped. Returns the one-entry list containing
// corev1.NamespaceAll when no valid entries remain.
func (cf *CommonFlags) VpaObjectNamespaces() []string {
	namespaces, err := ParseVpaObjectNamespaces(cf.VpaObjectNamespace)
	if err != nil {
		klog.ErrorS(err, "Invalid --vpa-object-namespace entries ignored")
	}
	if len(namespaces) == 0 {
		return []string{corev1.NamespaceAll}
	}
	return namespaces
}

// ValidateCommonConfig performs validation of the common flags
func ValidateCommonConfig(config *CommonFlags) {
	if len(config.VpaObjectNamespace) > 0 && len(config.IgnoredNamespaces()) > 0 {
		klog.ErrorS(nil, "--vpa-object-namespace and --ignored-vpa-object-namespaces are mutually exclusive and can't be set together.")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	if _, err := ParseVpaObjectNamespaces(config.VpaObjectNamespace); err != nil {
		klog.ErrorS(err, "Invalid --vpa-object-namespace")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}

// InitLoggingFlags initializes the logging flags
func InitLoggingFlags() {
	// Set the default log level to 4 (info)
	verbosity := flag.Lookup("v")
	if verbosity == nil {
		klog.Fatalf("Unable to find log level verbosity flag")
	}
	verbosity.Usage = "set the log level verbosity (default: 4)"
	err := flag.Set("v", "4")
	if err != nil {
		klog.Fatalf("Unable to set log level verbosity: %v", err)
	}

	// Set the default log level threshold for writing to standard error to 0 (info)
	threshold := flag.Lookup("stderrthreshold")
	if threshold == nil {
		klog.Fatalf("Unable to find log level threshold for writing to standard error flag")
	}
	threshold.Usage = "set the log level threshold for writing to standard error (default: info)"
	err = flag.Set("stderrthreshold", "0")
	if err != nil {
		klog.Fatalf("Unable to set log level threshold for writing to standard error: %v", err)
	}
}
