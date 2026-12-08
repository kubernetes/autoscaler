/*
Copyright The Kubernetes Authors.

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

package multinamespace

import (
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
)

// The functions below are getters for Factories.Informer. Each returns one
// resource's informer from a single factory.

// DaemonSets returns the DaemonSet informer of f.
func DaemonSets(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Apps().V1().DaemonSets().Informer()
}

// Deployments returns the Deployment informer of f.
func Deployments(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Apps().V1().Deployments().Informer()
}

// ReplicaSets returns the ReplicaSet informer of f.
func ReplicaSets(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Apps().V1().ReplicaSets().Informer()
}

// StatefulSets returns the StatefulSet informer of f.
func StatefulSets(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Apps().V1().StatefulSets().Informer()
}

// ReplicationControllers returns the ReplicationController informer of f.
func ReplicationControllers(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Core().V1().ReplicationControllers().Informer()
}

// Jobs returns the Job informer of f.
func Jobs(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Batch().V1().Jobs().Informer()
}

// CronJobs returns the CronJob informer of f.
func CronJobs(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Batch().V1().CronJobs().Informer()
}

// Pods returns the Pod informer of f.
func Pods(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Core().V1().Pods().Informer()
}

// LimitRanges returns the LimitRange informer of f.
func LimitRanges(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Core().V1().LimitRanges().Informer()
}
