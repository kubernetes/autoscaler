/*
Copyright 2018 The Kubernetes Authors.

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

// Package recommender (aka metrics_recommender) - code for metrics of VPA Recommender
package recommender

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics"
)

const (
	metricsNamespace = metrics.TopMetricsNamespace + "recommender"
)

type apiVersion string

const (
	v1beta1 apiVersion = "v1beta1"
	v1beta2 apiVersion = "v1beta2"
	v1      apiVersion = "v1"
)

var (
	vpaObjectCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Name:      "vpa_objects_count",
			Help:      "Number of VPA objects present in the cluster.",
		}, []string{"update_mode", "has_recommendation", "api", "matches_pods", "unsupported_config"},
	)

	recommendationLatency = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "recommendation_latency_seconds",
			Help:      "Time elapsed from creating a valid VPA configuration to the first recommendation.",
			Buckets:   []float64{1.0, 2.0, 5.0, 7.5, 10.0, 20.0, 30.0, 40.00, 50.0, 60.0, 90.0, 120.0, 150.0, 180.0, 240.0, 300.0, 600.0, 900.0, 1800.0},
		},
	)

	functionLatency = metrics.CreateExecutionTimeMetric(metricsNamespace,
		"Time spent in various parts of VPA Recommender main loop.")

	aggregateContainerStatesCount = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Name:      "aggregate_container_states_count",
			Help:      "Number of aggregate container states being tracked by the recommender",
		},
	)

	metricServerResponses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Name:      "metric_server_responses",
			Help:      "Count of responses to queries to metrics server",
		}, []string{"is_error", "client_name"},
	)

	prometheusClientRequestsCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Name:      "prometheus_client_api_requests_count",
			Help:      "Number of requests to a Prometheus API",
		}, []string{"code", "method"},
	)

	prometheusClientRequestsDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "prometheus_client_api_requests_duration_seconds",
			Help:      "Duration of requests to a Prometheus API",
			Buckets:   []float64{0.01, 0.02, 0.05, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1.0, 2.0, 5.0, 10.0, 20.0, 30.0, 60.0, 120.0, 300.0},
		}, []string{"code", "method"},
	)
)

const objectCounterCombosPerMode = 2 * 3 * 2 * 2

var (
	boolLabels       = [2]string{"false", "true"}
	apiVersionLabels = [3]apiVersion{v1beta1, v1beta2, v1}
	knownUpdateModes = initKnownUpdateModes()
)

func initKnownUpdateModes() []string {
	raw := vpa_types.GetUpdateModes()
	modes := make([]string, 0, len(raw))
	for m := range raw {
		modes = append(modes, string(m))
	}
	return modes
}

func knownModeIndex(mode string) int {
	for i, m := range knownUpdateModes {
		if m == mode {
			return i
		}
	}
	return -1
}

func apiVersionIndex(api apiVersion) int {
	switch api {
	case v1beta1:
		return 0
	case v1beta2:
		return 1
	case v1:
		return 2
	default:
		return -1
	}
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

type objectCounterKey struct {
	mode              string
	has               bool
	matchesPods       bool
	apiVersion        apiVersion
	unsupportedConfig bool
}

// ObjectCounter helps split all VPA objects into buckets
type ObjectCounter struct {
	// counts stores fixed buckets for known update modes (<= 8) x 24 bool/api combos,
	// avoiding allocating and hashing a ~144-entry map on every reconciliation tick.
	counts [8][objectCounterCombosPerMode]int
	extra  map[objectCounterKey]int
	mutex  sync.RWMutex
}

// Register initializes all metrics for VPA Recommender
func Register() {
	prometheus.MustRegister(vpaObjectCount, recommendationLatency, functionLatency, aggregateContainerStatesCount, metricServerResponses, prometheusClientRequestsCount, prometheusClientRequestsDuration)
}

// NewExecutionTimer provides a timer for Recommender's RunOnce execution
func NewExecutionTimer() *metrics.ExecutionTimer {
	return metrics.NewExecutionTimer(functionLatency)
}

// ObserveRecommendationLatency observes the time it took for the first recommendation to appear
func ObserveRecommendationLatency(created time.Time) {
	recommendationLatency.Observe(time.Since(created).Seconds())
}

// RecordAggregateContainerStatesCount records the number of containers being tracked by the recommender
func RecordAggregateContainerStatesCount(statesCount int) {
	aggregateContainerStatesCount.Set(float64(statesCount))
}

// RecordMetricsServerResponse records result of a query to metrics server
func RecordMetricsServerResponse(err error, clientName string) {
	metricServerResponses.WithLabelValues(strconv.FormatBool(err != nil), clientName).Inc()
}

// NewObjectCounter creates a new helper to split VPA objects into buckets
func NewObjectCounter() *ObjectCounter {
	obj := &ObjectCounter{}
	if len(knownUpdateModes) > len(obj.counts) {
		obj.extra = make(map[objectCounterKey]int)
		for _, m := range knownUpdateModes[len(obj.counts):] {
			for _, h := range []bool{false, true} {
				for _, api := range apiVersionLabels {
					for _, mp := range []bool{false, true} {
						for _, uc := range []bool{false, true} {
							obj.extra[objectCounterKey{
								mode:              m,
								has:               h,
								apiVersion:        api,
								matchesPods:       mp,
								unsupportedConfig: uc,
							}] = 0
						}
					}
				}
			}
		}
	}
	return obj
}

// Add updates the helper state to include the given VPA object
func (oc *ObjectCounter) Add(vpa *model.Vpa) {
	mode := vpa_types.UpdateModeRecreate
	if vpa.UpdateMode != nil && string(*vpa.UpdateMode) != "" {
		mode = *vpa.UpdateMode
	}

	modeStr := string(mode)
	has := vpa.HasRecommendation()
	api := apiVersion(vpa.APIVersion)
	matchesPods := vpa.HasMatchedPods()
	unsupported := vpa.ConditionActive(vpa_types.ConfigUnsupported)

	mIdx := knownModeIndex(modeStr)
	apiIdx := apiVersionIndex(api)
	if mIdx >= 0 && mIdx < len(oc.counts) && apiIdx >= 0 {
		slot := ((boolIndex(has)*len(apiVersionLabels)+apiIdx)*2+boolIndex(matchesPods))*2 + boolIndex(unsupported)
		oc.mutex.Lock()
		oc.counts[mIdx][slot]++
		oc.mutex.Unlock()
		return
	}

	key := objectCounterKey{
		mode:              modeStr,
		has:               has,
		apiVersion:        api,
		matchesPods:       matchesPods,
		unsupportedConfig: unsupported,
	}
	oc.mutex.Lock()
	if oc.extra == nil {
		oc.extra = make(map[objectCounterKey]int)
	}
	oc.extra[key]++
	oc.mutex.Unlock()
}

// Observe passes all the computed bucket values to metrics
func (oc *ObjectCounter) Observe() {
	oc.mutex.RLock()
	defer oc.mutex.RUnlock()
	for mIdx, modeStr := range knownUpdateModes {
		if mIdx >= len(oc.counts) {
			break
		}
		for h := range 2 {
			for apiIdx, api := range apiVersionLabels {
				for mp := range 2 {
					for uc := range 2 {
						slot := ((h*len(apiVersionLabels)+apiIdx)*2+mp)*2 + uc
						vpaObjectCount.WithLabelValues(
							modeStr,
							boolLabels[h],
							string(api),
							boolLabels[mp],
							boolLabels[uc],
						).Set(float64(oc.counts[mIdx][slot]))
					}
				}
			}
		}
	}
	for k, v := range oc.extra {
		vpaObjectCount.WithLabelValues(
			k.mode,
			boolLabels[boolIndex(k.has)],
			string(k.apiVersion),
			boolLabels[boolIndex(k.matchesPods)],
			boolLabels[boolIndex(k.unsupportedConfig)],
		).Set(float64(v))
	}
}

// NewPrometheusRoundTripperCounter creates a RoundTripper that counts Prometheus client API requests
func NewPrometheusRoundTripperCounter(roundTripper http.RoundTripper) promhttp.RoundTripperFunc {
	return promhttp.InstrumentRoundTripperCounter(prometheusClientRequestsCount, roundTripper)
}

// NewPrometheusRoundTripperDuration creates a RoundTripper that measures Prometheus client API requests duration
func NewPrometheusRoundTripperDuration(roundTripper http.RoundTripper) promhttp.RoundTripperFunc {
	return promhttp.InstrumentRoundTripperDuration(prometheusClientRequestsDuration, roundTripper)
}
