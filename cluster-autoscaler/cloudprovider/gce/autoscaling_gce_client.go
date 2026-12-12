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

package gce

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
	"sigs.k8s.io/cluster-autoscaler/pkg/utils/errors"
	"sigs.k8s.io/cluster-autoscaler/pkg/utils/klogx"

	gce "google.golang.org/api/compute/v1"
	klog "k8s.io/klog/v2"
)

const (
	defaultOperationPerCallTimeout = 30 * time.Second
	defaultOperationWaitTimeout    = 20 * time.Second
	defaultOperationPollInterval   = 100 * time.Millisecond
	// ErrorCodeQuotaExceeded is an error code used in InstanceErrorInfo if quota exceeded error occurs.
	ErrorCodeQuotaExceeded = "QUOTA_EXCEEDED"

	// ErrorCodeResourcePoolExhausted is an error code used in InstanceErrorInfo if requested resources
	// cannot be provisioned by cloud provider.
	ErrorCodeResourcePoolExhausted = "RESOURCE_POOL_EXHAUSTED"

	// ErrorCodeConfigurationAvailability is an error code used in InstanceErrorInfo if the requested
	// machine type and configuration combination is not supported in the zone.
	ErrorCodeConfigurationAvailability = "CONFIGURATION_AVAILABILITY"

	errorDetailReasonConfigurationAvailability = "configuration_availability"

	// ErrorCodeInsufficientCapacity is an error code used in InstanceErrorInfo if there is insufficient capacity.
	ErrorCodeInsufficientCapacity = "INSUFFICIENT_CAPACITY"

	// ErrorIPSpaceExhausted is an error code used in InstanceErrorInfo if the IP space has been
	// exhausted.
	ErrorIPSpaceExhausted = "IP_SPACE_EXHAUSTED"

	// ErrorCodePermissions is an error code used in InstanceErrorInfo if the user is facing
	// permissions error
	ErrorCodePermissions = "PERMISSIONS_ERROR"

	// ErrorCodeVmExternalIpAccessPolicyConstraint is an error code in InstanceErrorInfo if the user
	// is facing errors caused by vmExternalIpAccess policy constraint misconfiguration.
	ErrorCodeVmExternalIpAccessPolicyConstraint = "VM_EXTERNAL_IP_ACCESS_POLICY_CONSTRAINT"

	// ErrorInvalidReservation is an error code for InstanceErrorInfo if the node group couldn't
	// be scaled up because the reservation associated with the MIG was invalid.
	ErrorInvalidReservation = "INVALID_RESERVATION"

	// ErrorReservationNotFound is an error code for InstanceErrorInfo if the node group couldn't
	// be scaled up because no reservation was found, or the reservation was in different location,
	// or the reservation was incorrectly shared.
	ErrorReservationNotFound = "RESERVATION_NOT_FOUND"

	// ErrorReservationNotReady is an error code for InstanceErrorInfo if the node group couldn't
	// be scaled up because the associated reservation was not ready.
	ErrorReservationNotReady = "RESERVATION_NOT_READY"

	// ErrorReservationCapacityExceeded is an error code for InstanceErrorInfo if the node group couldn't
	// be scaled up because the associated reservation's capacity has been exceeded.
	ErrorReservationCapacityExceeded = "RESERVATION_CAPACITY_EXCEEDED"

	errorDetailReasonMachineUnavailableInReservation = "MACHINE_UNAVAILABLE_IN_RESERVATION"

	// ErrorReservationIncompatible is an error code for InstanceErrorInfo if the node group couldn't
	// be scaled up because the associated reservation is not compatible with the node group.
	ErrorReservationIncompatible = "RESERVATION_INCOMPATIBLE"

	// ErrorAutomaticReservationsNotAvailable happens if there is no automatic reservation with
	// matching prespun instance properties, when using affinity ANY_RESERVATION_THEN_FAIL.
	ErrorAutomaticReservationsNotAvailable = "AUTOMATIC_RESERVATIONS_NOT_AVAILABLE"

	// ErrorAutomaticReservationsNoCapacity happens when trying to create an instance with
	// affinity ANY_RESERVATION_THEN_FAIL but all reservations are full.
	ErrorAutomaticReservationsNoCapacity = "AUTOMATIC_RESERVATIONS_NO_CAPACITY"

	// ErrorUnsupportedTpuConfiguration is an error code for InstanceErrorInfo if the
	// node group couldn't be scaled up because of invalid TPU configuration.
	ErrorUnsupportedTpuConfiguration = "UNSUPPORTED_TPU_CONFIGURATION"

	// ErrorCodeCloudKms is an error code used in InstanceErrorInfo if there were
	// Cloud Key Management Service (KMS) issues.
	ErrorCodeCloudKms = "CLOUD_KMS_ERROR"

	// ErrorCodeOther is an error code used in InstanceErrorInfo if other error occurs.
	ErrorCodeOther = "OTHER"

	// MaxInstancesLogged is the maximum number of instances for which we will
	// log detailed information for each Instance.List API call
	MaxInstancesLogged = 20
)

var (
	regexReservationErrors = []*regexp.Regexp{
		regexp.MustCompile("Incompatible AggregateReservation VMFamily"),
		regexp.MustCompile("Could not find the given reservation with the following name"),
		regexp.MustCompile("must use ReservationAffinity of"),
		regexp.MustCompile("The reservation must exist in the same project as the instance"),
		regexp.MustCompile("only compatible with Aggregate Reservations"),
		regexp.MustCompile("Please target a reservation with workload_type ="),
		regexp.MustCompile("AggregateReservation VMFamily: should be a (.*) VM Family for instance with (.*) machine type"),
		regexp.MustCompile("VM Family: (.*) is not supported for aggregate reservations. It must be one of"),
		regexp.MustCompile("Reservation (.*) is incorrect for the requested resources"),
		regexp.MustCompile("Zone does not currently have sufficient capacity for the requested resources"),
	}
	automaticReservationsNoCapacityRegexp    = regexp.MustCompile("All automatic reservations in your project, or shared with your project, are fully consumed")
	automaticReservationsNotAvailableRegexp  = regexp.MustCompile("There is no automatic reservation matching the instance in your project")
	vmExternalIpAccessPolicyConstraintRegexp = regexp.MustCompile(`Constraint constraints/compute.vmExternalIpAccess violated for project`)
	reservationNotFoundRegexp                = regexp.MustCompile("Specified reservations? (.*) do(es)? not exist")
	reservationCapacityExceededRegexp        = regexp.MustCompile("Specified reservation (.*) does not have available resources for the request.")
)

// GceInstance extends cloudprovider.Instance with GCE specific numeric id.
type GceInstance struct {
	cloudprovider.Instance
	NumericId            uint64
	Igm                  GceRef
	InstanceTemplateName string
	// GCEStatus is used to describe instance statuses that
	// are not included in cloudprovider.InstanceStatus.
	GCEStatus string
}

// AutoscalingGceClient is used for communicating with GCE API.
type AutoscalingGceClient interface {
	// reading resources
	FetchMachineType(ctx context.Context, zone, machineType string) (*gce.MachineType, error)
	FetchMachineTypes(zone string) ([]*gce.MachineType, error)
	FetchAllMigs(zone string) ([]*gce.InstanceGroupManager, error)
	FetchAllInstances(ctx context.Context, project, zone string, filter string) ([]GceInstance, error)
	FetchMig(ctx context.Context, migRef GceRef) (*gce.InstanceGroupManager, error)
	FetchMigTargetSize(context.Context, GceRef) (int64, error)
	FetchMigBasename(context.Context, GceRef) (string, error)
	FetchMigInstances(context.Context, GceRef) ([]GceInstance, error)
	FetchMigTemplateName(ctx context.Context, migRef GceRef) (InstanceTemplateName, error)
	FetchMigTemplate(ctx context.Context, migRef GceRef, templateName string, regional bool) (*gce.InstanceTemplate, error)
	FetchMigsWithName(ctx context.Context, zone string, filter *regexp.Regexp) ([]string, error)
	FetchZones(ctx context.Context, region string) ([]string, error)
	FetchAvailableCpuPlatforms() (map[string][]string, error)
	FetchAvailableDiskTypes(zone string) ([]string, error)
	FetchReservations() ([]*gce.Reservation, error)
	FetchReservationsInProject(projectId string) ([]*gce.Reservation, error)
	FetchListManagedInstancesResults(ctx context.Context, migRef GceRef) (string, error)

	// modifying resources
	ResizeMig(context.Context, GceRef, int64) error
	DeleteInstances(ctx context.Context, migRef GceRef, instances []GceRef) error
	CreateInstances(context.Context, GceRef, string, int64, []string) ([]string, error)

	// WaitForOperation can be used to poll GCE operations until completion/timeout using WAIT calls.
	// Calling this is normally not needed when interacting with the client, other methods should call it internally.
	// Can be used to extend the interface with more methods outside of this package.
	WaitForOperation(ctx context.Context, operationName, operationType, project, zone string) error
}

type autoscalingGceClientV1 struct {
	gceService *gce.Service

	projectId string
	domainUrl string

	// Amount of time to wait for operation before terminating
	operationWaitTimeout time.Duration
	// Time interval between wait calls
	operationPollInterval   time.Duration
	operationPerCallTimeout time.Duration
}

// NewAutoscalingGceClientV1WithTimeout creates a new client with custom timeouts
// for communicating with GCE v1 API
func NewAutoscalingGceClientV1WithTimeout(client *http.Client, projectId string, userAgent string, waitTimeout time.Duration, pollInterval time.Duration) (*autoscalingGceClientV1, error) {
	gceService, err := gce.NewService(context.Background(), option.WithHTTPClient(client))
	if err != nil {
		return nil, err
	}
	gceService.UserAgent = userAgent

	return &autoscalingGceClientV1{
		projectId:               projectId,
		gceService:              gceService,
		operationWaitTimeout:    waitTimeout,
		operationPollInterval:   pollInterval,
		operationPerCallTimeout: defaultOperationPerCallTimeout,
	}, nil
}

// NewAutoscalingGceClientV1 creates a new client for communicating with GCE v1 API.
func NewAutoscalingGceClientV1(client *http.Client, projectId string, userAgent string) (*autoscalingGceClientV1, error) {
	return NewAutoscalingGceClientV1WithTimeout(client, projectId, userAgent, defaultOperationWaitTimeout, defaultOperationPollInterval)
}

// NewCustomAutoscalingGceClientV1 creates a new client using custom server url and timeouts
// for communicating with GCE v1 API.
func NewCustomAutoscalingGceClientV1(client *http.Client, projectId, serverUrl, userAgent, domainUrl string, waitTimeout time.Duration, pollInterval time.Duration) (*autoscalingGceClientV1, error) {
	gceService, err := gce.NewService(context.Background(), option.WithHTTPClient(client))
	if err != nil {
		return nil, err
	}
	gceService.BasePath = serverUrl
	gceService.UserAgent = userAgent

	return &autoscalingGceClientV1{
		projectId:               projectId,
		gceService:              gceService,
		domainUrl:               domainUrl,
		operationWaitTimeout:    waitTimeout,
		operationPollInterval:   pollInterval,
		operationPerCallTimeout: defaultOperationPerCallTimeout,
	}, nil
}

func (client *autoscalingGceClientV1) FetchMachineType(ctx context.Context, zone, machineType string) (*gce.MachineType, error) {
	registerRequest("machine_types", "get")
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	resp, err := client.gceService.MachineTypes.Get(client.projectId, zone, machineType).Context(ctx).Do()
	emitGceLatency("machine_types", "get", resp, err, start)
	return resp, err
}

func (client *autoscalingGceClientV1) FetchMachineTypes(zone string) ([]*gce.MachineType, error) {
	registerRequest("machine_types", "list")
	start := time.Now()
	lastRequestStart := start
	var machineTypes []*gce.MachineType
	err := client.gceService.MachineTypes.List(client.projectId, zone).Pages(
		context.TODO(),
		func(page *gce.MachineTypeList) error {
			emitGceLatency("machine_types", "list_page", page, nil, lastRequestStart)
			machineTypes = append(machineTypes, page.Items...)
			lastRequestStart = time.Now()
			return nil
		})
	emitGceLatency("machine_types", "list", nil, err, start)
	if err != nil {
		emitGceLatency("machine_types", "list_page", nil, err, lastRequestStart)
		return nil, err
	}
	return machineTypes, nil
}

func (client *autoscalingGceClientV1) FetchAllMigs(zone string) ([]*gce.InstanceGroupManager, error) {
	registerRequest("instance_group_managers", "list")
	start := time.Now()
	lastRequestStart := start
	var migs []*gce.InstanceGroupManager
	err := client.gceService.InstanceGroupManagers.List(client.projectId, zone).Pages(
		context.TODO(),
		func(page *gce.InstanceGroupManagerList) error {
			emitGceLatency("instance_group_managers", "list_page", page, nil, lastRequestStart)
			migs = append(migs, page.Items...)
			lastRequestStart = time.Now()
			return nil
		})
	emitGceLatency("instance_group_managers", "list", nil, err, start)
	if err != nil {
		emitGceLatency("instance_group_managers", "list_page", nil, err, lastRequestStart)
		return nil, err
	}
	return migs, nil
}

func (client *autoscalingGceClientV1) FetchMig(ctx context.Context, migRef GceRef) (*gce.InstanceGroupManager, error) {
	registerRequest("instance_group_managers", "get")
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	igm, err := client.gceService.InstanceGroupManagers.Get(migRef.Project, migRef.Zone, migRef.Name).Context(ctx).Do()
	emitGceLatency("instance_group_managers", "get", igm, err, start)
	if err != nil {
		if err, ok := err.(*googleapi.Error); ok {
			if err.Code == http.StatusNotFound {
				return nil, errors.NewAutoscalerError(errors.NodeGroupDoesNotExistError, err.Error())
			}
		}
		return nil, err
	}
	return igm, nil
}

func (client *autoscalingGceClientV1) FetchMigTargetSize(ctx context.Context, migRef GceRef) (int64, error) {
	igm, err := client.FetchMig(ctx, migRef)
	if err != nil {
		return 0, err
	}
	return igm.TargetSize + igm.TargetSuspendedSize, nil
}

func (client *autoscalingGceClientV1) FetchMigBasename(ctx context.Context, migRef GceRef) (string, error) {
	igm, err := client.FetchMig(ctx, migRef)
	if err != nil {
		return "", err
	}
	return igm.BaseInstanceName, nil
}

func (client *autoscalingGceClientV1) FetchListManagedInstancesResults(ctx context.Context, migRef GceRef) (string, error) {
	igm, err := client.FetchMig(ctx, migRef)
	if err != nil {
		return "", err
	}
	return igm.ListManagedInstancesResults, nil
}

func (client *autoscalingGceClientV1) ResizeMig(ctx context.Context, migRef GceRef, size int64) error {
	registerRequest("instance_group_managers", "resize")
	start := time.Now()
	reqCtx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	op, err := client.gceService.InstanceGroupManagers.Resize(migRef.Project, migRef.Zone, migRef.Name, size).Context(reqCtx).Do()
	emitGceLatency("instance_group_managers", "resize", op, err, start)
	if err != nil {
		return err
	}
	return client.WaitForOperation(ctx, op.Name, op.OperationType, migRef.Project, migRef.Zone)
}

func (client *autoscalingGceClientV1) CreateInstances(ctx context.Context, migRef GceRef, baseName string, delta int64, existingInstanceProviderIds []string) ([]string, error) {
	registerRequest("instance_group_managers", "create_instances")
	start := time.Now()
	reqCtx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	req := gce.InstanceGroupManagersCreateInstancesRequest{}
	instanceNames := instanceIdsToNamesMap(ctx, existingInstanceProviderIds)
	req.Instances = make([]*gce.PerInstanceConfig, 0, delta)
	createdIds := make([]string, delta)
	for i := range delta {
		newInstanceName := generateInstanceName(ctx, baseName, instanceNames)
		instanceNames[newInstanceName] = true
		req.Instances = append(req.Instances, &gce.PerInstanceConfig{Name: newInstanceName})
		ref := GceRef{migRef.Project, migRef.Zone, newInstanceName}
		createdIds[i] = ref.ToProviderId()
	}

	op, err := client.gceService.InstanceGroupManagers.CreateInstances(migRef.Project, migRef.Zone, migRef.Name, &req).Context(reqCtx).Do()
	emitGceLatency("instance_group_managers", "create_instances", op, err, start)
	if err != nil {
		return nil, err
	}
	return createdIds, client.WaitForOperation(ctx, op.Name, op.OperationType, migRef.Project, migRef.Zone)
}

func instanceIdsToNamesMap(ctx context.Context, instanceProviderIds []string) map[string]bool {
	logger := klog.FromContext(ctx)
	instanceNames := make(map[string]bool, len(instanceProviderIds))
	for _, inst := range instanceProviderIds {
		ref, err := GceRefFromProviderId(inst)
		if err != nil {
			logger.Info("Failed to extract instance name from id", "instanceId", inst, "err", err)
		} else {
			inst = ref.Name
		}
		instanceNames[inst] = true
	}
	return instanceNames
}

// WaitForOperation can be used to poll GCE operations until completion/timeout using WAIT calls.
// Calling this is normally not needed when interacting with the client, other methods should call it internally.
// Can be used to extend the interface with more methods outside of this package.
func (client *autoscalingGceClientV1) WaitForOperation(ctx context.Context, operationName, operationType, project, zone string) error {
	logger := klog.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, client.operationWaitTimeout)
	defer cancel()

	start := time.Now()
	for {
		logger.V(4).Info("Waiting for operation", "operationType", operationType, "operationName", operationName, "project", project, "zone", zone)
		registerRequest("zone_operations", "wait")
		requestStart := time.Now()
		op, err := client.gceService.ZoneOperations.Wait(project, zone, operationName).Context(ctx).Do()
		emitGceLatency("zone_operations", "wait", op, err, requestStart)
		if err != nil {
			emitGceLatency("zone_operations", "wait_polling", op, err, start)
			return fmt.Errorf("error while waiting for operation %s/%s: %w", operationType, operationName, err)
		}
		logger.V(4).Info("Operation status", "operationType", operationType, "operationName", operationName, "project", project, "zone", zone, "status", op.Status)
		if op.Status == "DONE" {
			emitGceLatency("zone_operations", "wait_polling", op, err, start)
			if op.Error != nil {
				errBytes, err := op.Error.MarshalJSON()
				if err != nil {
					errBytes = []byte(fmt.Sprintf("operation failed, but error couldn't be recovered: %v", err))
				}
				return fmt.Errorf("error while waiting for operation %s/%s: %s", operationType, operationName, errBytes)
			}

			return nil
		}

		// NOTE: sleep in order not to overload server, as potentially response may be returned immediately
		time.Sleep(client.operationPollInterval)
	}
}

func (client *autoscalingGceClientV1) DeleteInstances(ctx context.Context, migRef GceRef, instances []GceRef) error {
	registerRequest("instance_group_managers", "delete_instances")
	start := time.Now()
	reqCtx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	req := gce.InstanceGroupManagersDeleteInstancesRequest{
		Instances:                      []string{},
		SkipInstancesOnValidationError: true,
	}
	for _, i := range instances {
		req.Instances = append(req.Instances, GenerateInstanceUrl(client.domainUrl, i))
	}
	op, err := client.gceService.InstanceGroupManagers.DeleteInstances(migRef.Project, migRef.Zone, migRef.Name, &req).Context(reqCtx).Do()
	emitGceLatency("instance_group_managers", "delete_instances", op, err, start)
	if err != nil {
		return err
	}
	return client.WaitForOperation(ctx, op.Name, op.OperationType, migRef.Project, migRef.Zone)
}

func (client *autoscalingGceClientV1) FetchAllInstances(ctx context.Context, project, zone, filter string) ([]GceInstance, error) {
	logger := klog.FromContext(ctx)
	registerRequest("instances", "list")
	start := time.Now()
	lastRequestStart := start
	instances := make([]GceInstance, 0)
	loggingQuota := klogx.NewLoggingQuota(MaxInstancesLogged)
	err := client.gceService.Instances.List(project, zone).Filter(filter).Pages(ctx, func(page *gce.InstanceList) error {
		emitGceLatency("instances", "list_page", page, nil, lastRequestStart)
		for _, gceInstance := range page.Items {
			instance, err := externalToInternalInstance(gceInstance, loggingQuota)
			if err != nil {
				logger.Error(err, "Error converting instance to GceInstance")
				continue
			}
			instances = append(instances, instance)
		}
		lastRequestStart = time.Now()
		return nil
	})
	emitGceLatency("instances", "list", nil, err, start)
	if err != nil {
		emitGceLatency("instances", "list_page", nil, err, lastRequestStart)
		logger.Error(err, "Failed listing Instances", "zone", zone, "project", project)
		return nil, err
	}
	klogx.V(5).Over(loggingQuota).Infof("Unable to parse IGM for %v other instances", -loggingQuota.Left())
	return instances, nil
}

func externalToInternalInstance(gceInstance *gce.Instance, loggingQuota *klogx.Quota) (GceInstance, error) {
	if gceInstance == nil {
		return GceInstance{}, fmt.Errorf("instance should not be <nil>")
	}
	ref, err := ParseInstanceUrlRef(gceInstance.SelfLink)
	if err != nil {
		return GceInstance{}, fmt.Errorf("received error while parsing of the instance url: %v", err)
	}
	return GceInstance{
		Instance: cloudprovider.Instance{
			Id: ref.ToProviderId(),
			Status: &cloudprovider.InstanceStatus{
				State: instanceLifeCycleToInstanceState(gceInstance.Status),
			},
		},
		NumericId: gceInstance.Id,
		Igm:       createIgmRef(gceInstance, ref.Project, loggingQuota),
		GCEStatus: gceInstance.Status,
	}, nil
}

func createIgmRef(gceInstance *gce.Instance, project string, loggingQuota *klogx.Quota) GceRef {
	createdBy := ""
	for _, item := range gceInstance.Metadata.Items {
		if item.Key == "created-by" && item.Value != nil {
			createdBy = *item.Value
		}
	}
	if createdBy == "" {
		klogx.V(5).UpTo(loggingQuota).Infof("Unable to find 'created-by' field for the instance %v", gceInstance.SelfLink)
		return GceRef{}
	}
	igmRef, err := ParseIgmUrlRef(createdBy)
	if err != nil {
		klogx.V(5).UpTo(loggingQuota).Infof("Unable to parse IGM for %v because of %v", gceInstance.SelfLink, err)
		return GceRef{}
	}
	// project is overwritten to make it compatible with CA mig refs which uses project
	// name instead of project number. igm url has project number not project name.
	igmRef.Project = project
	return igmRef
}

func (client *autoscalingGceClientV1) FetchMigInstances(ctx context.Context, migRef GceRef) ([]GceInstance, error) {
	logger := klog.FromContext(ctx)
	registerRequest("instance_group_managers", "list_managed_instances")
	start := time.Now()
	lastRequestStart := start
	b := newInstanceListBuilder(migRef)
	err := client.gceService.InstanceGroupManagers.ListManagedInstances(migRef.Project, migRef.Zone, migRef.Name).Pages(
		ctx,
		func(page *gce.InstanceGroupManagersListManagedInstancesResponse) error {
			emitGceLatency("instance_group_managers", "list_managed_instances_page", page, nil, lastRequestStart)
			err := b.loadPage(page)
			lastRequestStart = time.Now()
			return err
		})
	emitGceLatency("instance_group_managers", "list_managed_instances", nil, err, start)
	if err != nil {
		emitGceLatency("instance_group_managers", "list_managed_instances_page", nil, err, lastRequestStart)
		logger.V(4).Info("Failed MIG info request", "mig", migRef, "err", err)
		return nil, err
	}
	return b.build(ctx), nil
}

type instanceListBuilder struct {
	migRef            GceRef
	errorCodeCounts   map[string]int
	errorLoggingQuota *klogx.Quota
	infos             []GceInstance
}

func newInstanceListBuilder(migRef GceRef) *instanceListBuilder {
	return &instanceListBuilder{
		migRef:            migRef,
		errorCodeCounts:   make(map[string]int),
		errorLoggingQuota: klogx.NewLoggingQuota(100),
	}
}

func (i *instanceListBuilder) loadPage(page *gce.InstanceGroupManagersListManagedInstancesResponse) error {
	if i.infos == nil {
		i.infos = make([]GceInstance, 0, len(page.ManagedInstances))
	}
	for _, gceInstance := range page.ManagedInstances {
		ref, err := ParseInstanceUrlRef(gceInstance.Instance)
		if err != nil {
			klog.Errorf("Received error while parsing of the instance url: %v", err)
			continue
		}
		instance := i.gceInstanceToInstance(ref, gceInstance)
		i.infos = append(i.infos, instance)
	}
	return nil
}

func (i *instanceListBuilder) gceInstanceToInstance(ref GceRef, gceInstance *gce.ManagedInstance) GceInstance {
	instance := GceInstance{
		Instance: cloudprovider.Instance{
			Id: ref.ToProviderId(),
			Status: &cloudprovider.InstanceStatus{
				State: getInstanceState(gceInstance.CurrentAction),
			},
		},
		NumericId: gceInstance.Id,
		GCEStatus: gceInstance.InstanceStatus,
	}

	if gceInstance.Version != nil {
		instanceTemplate, err := InstanceTemplateNameFromUrl(gceInstance.Version.InstanceTemplate)
		if err == nil {
			instance.InstanceTemplateName = instanceTemplate.Name
		}
	}

	if instance.Status.State != cloudprovider.InstanceCreating {
		return instance
	}

	var errorInfo *cloudprovider.InstanceErrorInfo
	errorMessages := []string{}
	lastAttemptErrors := getLastAttemptErrors(gceInstance)
	for _, instanceError := range lastAttemptErrors {
		i.errorCodeCounts[instanceError.Code]++
		newErrorInfo := GetInstanceErrorInfo(InstanceError{
			Code:           instanceError.Code,
			Message:        instanceError.Message,
			Reasons:        getErrorDetailReasons(instanceError),
			InstanceStatus: gceInstance.InstanceStatus,
		}, errorInfo)
		if newErrorInfo != nil {
			// override older error
			errorInfo = newErrorInfo
		} else {
			// no error
			continue
		}
		if instanceError.Message != "" {
			errorMessages = append(errorMessages, instanceError.Message)
		}
	}
	if errorInfo != nil {
		errorInfo.ErrorMessage = strings.Join(errorMessages, "; ")
		instance.Status.ErrorInfo = errorInfo
	}

	if len(lastAttemptErrors) > 0 {
		gceInstanceJSONBytes, err := gceInstance.MarshalJSON()
		var gceInstanceJSON string
		if err != nil {
			gceInstanceJSON = fmt.Sprintf("Got error from MarshalJSON; %v", err)
		} else {
			gceInstanceJSON = string(gceInstanceJSONBytes)
		}
		klogx.V(4).UpTo(i.errorLoggingQuota).Infof("Got GCE instance which is being created and has lastAttemptErrors; gceInstance=%v; errorInfo=%#v", gceInstanceJSON, errorInfo)
	}

	return instance
}

func (i *instanceListBuilder) build(ctx context.Context) []GceInstance {
	logger := klog.FromContext(ctx)
	klogx.V(4).Over(i.errorLoggingQuota).Infof("Got %v other GCE instances being created with lastAttemptErrors", -i.errorLoggingQuota.Left())
	if len(i.errorCodeCounts) > 0 {
		logger.Info("Spotted following instance creation error codes", "errorCodeCounts", i.errorCodeCounts)
	}
	return i.infos
}

// InstanceError describes a single instance creation error reported by GCE,
// together with the status of the instance it was reported for.
type InstanceError struct {
	// Code is the error code, e.g. "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS".
	Code string
	// Message is the human-readable error message.
	Message string
	// Reasons are the ErrorInfo reasons taken from the structured error details,
	// e.g. "configuration_availability". Empty if the error has no such details.
	Reasons []string
	// InstanceStatus is the status of the instance the error was reported for.
	InstanceStatus string
}

// GetErrorInfo maps the error code, error message and instance status to CA instance error info
func GetErrorInfo(errorCode, errorMessage, instanceStatus string, previousErrorInfo *cloudprovider.InstanceErrorInfo) *cloudprovider.InstanceErrorInfo {
	return GetInstanceErrorInfo(InstanceError{
		Code:           errorCode,
		Message:        errorMessage,
		InstanceStatus: instanceStatus,
	}, previousErrorInfo)
}

// GetInstanceErrorInfo maps the instance error to CA instance error info.
func GetInstanceErrorInfo(instanceError InstanceError, previousErrorInfo *cloudprovider.InstanceErrorInfo) *cloudprovider.InstanceErrorInfo {
	if isConfigurationAvailabilityError(instanceError.Code, instanceError.Reasons) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorCodeConfigurationAvailability,
		}
	} else if isResourcePoolExhaustedErrorCode(instanceError.Code) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OutOfResourcesErrorClass,
			ErrorCode:  ErrorCodeResourcePoolExhausted,
		}
	} else if isInsufficientCapacityErrorCode(instanceError.Code) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OutOfResourcesErrorClass,
			ErrorCode:  ErrorCodeInsufficientCapacity,
		}
	} else if isQuotaExceededErrorCode(instanceError.Code) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OutOfResourcesErrorClass,
			ErrorCode:  ErrorCodeQuotaExceeded,
		}
	} else if isIPSpaceExhaustedErrorCode(instanceError.Code) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorIPSpaceExhausted,
		}
	} else if isPermissionsError(instanceError.Code) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorCodePermissions,
		}
	} else if isVmExternalIpAccessPolicyConstraintError(instanceError.Code, instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorCodeVmExternalIpAccessPolicyConstraint,
		}
	} else if isReservationNotReady(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorReservationNotReady,
		}
	} else if isInvalidReservationError(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorInvalidReservation,
		}
	} else if isReservationNotFound(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorReservationNotFound,
		}
	} else if isReservationCapacityExceeded(instanceError.Message, instanceError.Reasons) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorReservationCapacityExceeded,
		}
	} else if isReservationIncompatible(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorReservationIncompatible,
		}
	} else if isTpuConfigurationInvalidError(instanceError.Code, instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorUnsupportedTpuConfiguration,
		}
	} else if isAutomaticReservationNotAvailableError(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorAutomaticReservationsNotAvailable,
		}
	} else if isAutomaticReservationsNoCapacity(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorAutomaticReservationsNoCapacity,
		}
	} else if isCloudKmsError(instanceError.Message) {
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorCodeCloudKms,
		}
	} else if isInstanceStatusNotRunningYet(instanceError.InstanceStatus) {
		if previousErrorInfo != nil {
			// keep the current error
			return previousErrorInfo
		}
		return &cloudprovider.InstanceErrorInfo{
			ErrorClass: cloudprovider.OtherErrorClass,
			ErrorCode:  ErrorCodeOther,
		}
	}
	return nil
}

func getInstanceState(currentAction string) cloudprovider.InstanceState {
	switch currentAction {
	case "CREATING", "RECREATING", "CREATING_WITHOUT_RETRIES":
		return cloudprovider.InstanceCreating
	case "ABANDONING", "DELETING":
		return cloudprovider.InstanceDeleting
	default:
		return cloudprovider.InstanceRunning
	}
}

func instanceLifeCycleToInstanceState(status string) cloudprovider.InstanceState {
	switch status {
	case "PROVISIONING", "STAGING":
		return cloudprovider.InstanceCreating
	case "STOPPING", "TERMINATED":
		return cloudprovider.InstanceDeleting
	default:
		return cloudprovider.InstanceRunning
	}
}

func getLastAttemptErrors(instance *gce.ManagedInstance) []*gce.ManagedInstanceLastAttemptErrorsErrors {
	if instance.LastAttempt != nil && instance.LastAttempt.Errors != nil {
		return instance.LastAttempt.Errors.Errors
	}
	return nil
}

// getErrorDetailReasons returns all ErrorInfo reasons attached to the instance error.
//
// ErrorDetails is a repeated field with no defined order, and GCE reports several
// constraints hit by one request as a comma-separated list in a single reason, e.g.
// "gpu_availability,local_ssd_availability" (see
// https://cloud.google.com/compute/docs/troubleshooting/troubleshooting-resource-availability).
// Every detail is therefore scanned and every reason split, so that classification
// depends neither on the position of a detail nor on the position of a reason in the list.
func getErrorDetailReasons(instanceError *gce.ManagedInstanceLastAttemptErrorsErrors) []string {
	if instanceError == nil {
		return nil
	}
	var reasons []string
	for _, detail := range instanceError.ErrorDetails {
		if detail == nil || detail.ErrorInfo == nil {
			continue
		}
		for _, reason := range strings.Split(detail.ErrorInfo.Reason, ",") {
			if reason = strings.TrimSpace(reason); reason != "" {
				reasons = append(reasons, reason)
			}
		}
	}
	return reasons
}

// isConfigurationAvailabilityError reports whether a resource pool exhausted error was
// caused by a machine type and configuration that the zone does not support. The
// configuration reason takes precedence over any other reason reported with it: such
// a request keeps failing on retry, unlike a temporary lack of resources.
func isConfigurationAvailabilityError(errorCode string, errorDetailReasons []string) bool {
	return isResourcePoolExhaustedErrorCode(errorCode) && slices.Contains(errorDetailReasons, errorDetailReasonConfigurationAvailability)
}

func isResourcePoolExhaustedErrorCode(errorCode string) bool {
	return errorCode == "RESOURCE_POOL_EXHAUSTED" || errorCode == "ZONE_RESOURCE_POOL_EXHAUSTED" || errorCode == "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"
}

func isInsufficientCapacityErrorCode(errorCode string) bool {
	return errorCode == "INSUFFICIENT_CAPACITY"
}

func isQuotaExceededErrorCode(errorCode string) bool {
	return strings.Contains(errorCode, "QUOTA")
}

func isIPSpaceExhaustedErrorCode(errorCode string) bool {
	return strings.Contains(errorCode, "IP_SPACE_EXHAUSTED")
}

func isPermissionsError(errorCode string) bool {
	return strings.Contains(errorCode, "PERMISSIONS_ERROR")
}

func isVmExternalIpAccessPolicyConstraintError(errorCode, errorMessage string) bool {
	return strings.Contains(errorCode, "CONDITION_NOT_MET") && vmExternalIpAccessPolicyConstraintRegexp.MatchString(errorMessage)
}

func isTpuConfigurationInvalidError(errorCode, errorMessage string) bool {
	return strings.Contains(errorCode, "CONDITION_NOT_MET") &&
		strings.Contains(errorMessage, "Unsupported TPU configuration")
}

func isCloudKmsError(errorMessage string) bool {
	return strings.Contains(errorMessage, "Cloud KMS error")
}

func isInstanceStatusNotRunningYet(instanceStatus string) bool {
	return instanceStatus == "" || instanceStatus == "PROVISIONING" || instanceStatus == "STAGING"
}

func isReservationNotReady(errorMessage string) bool {
	return strings.Contains(errorMessage, "it requires reservation to be in READY state")
}

func isReservationNotFound(errorMessage string) bool {
	return reservationNotFoundRegexp.MatchString(errorMessage)
}

// isReservationCapacityExceeded reports whether an instance creation error indicates
// that the target reservation has no available capacity for the request.
func isReservationCapacityExceeded(errorMessage string, errorDetailReasons []string) bool {
	if slices.Contains(errorDetailReasons, errorDetailReasonMachineUnavailableInReservation) {
		return true
	}
	return reservationCapacityExceededRegexp.MatchString(errorMessage)
}

func isReservationIncompatible(errorMessage string) bool {
	pattern := "No available resources in specified reservations"
	return strings.Contains(errorMessage, pattern)
}

func isAutomaticReservationNotAvailableError(errorMessage string) bool {
	return automaticReservationsNotAvailableRegexp.MatchString(errorMessage)
}

func isAutomaticReservationsNoCapacity(errorMessage string) bool {
	return automaticReservationsNoCapacityRegexp.MatchString(errorMessage)
}

func isInvalidReservationError(errorMessage string) bool {
	for _, re := range regexReservationErrors {
		if re.MatchString(errorMessage) {
			return true
		}
	}
	return false
}

func generateInstanceName(ctx context.Context, baseName string, existingNames map[string]bool) string {
	logger := klog.FromContext(ctx)
	for i := 0; i < 100; i++ {
		name := fmt.Sprintf("%v-%v", baseName, rand.String(4))
		if ok, _ := existingNames[name]; !ok {
			return name
		}
	}
	logger.Info("Unable to create unique name for a new instance, duplicate name might occur")
	name := fmt.Sprintf("%v-%v", baseName, rand.String(4))
	return name
}

func (client *autoscalingGceClientV1) FetchZones(ctx context.Context, region string) ([]string, error) {
	registerRequest("regions", "get")
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	r, err := client.gceService.Regions.Get(client.projectId, region).Context(ctx).Do()
	emitGceLatency("regions", "get", r, err, start)
	if err != nil {
		return nil, fmt.Errorf("cannot get zones for GCE region %s: %v", region, err)
	}
	zones := make([]string, len(r.Zones))
	for i, link := range r.Zones {
		zones[i] = path.Base(link)
	}
	return zones, nil
}

func (client *autoscalingGceClientV1) FetchAvailableCpuPlatforms() (map[string][]string, error) {
	start := time.Now()
	lastRequestStart := start
	availableCpuPlatforms := make(map[string][]string)
	err := client.gceService.Zones.List(client.projectId).Pages(
		context.TODO(),
		func(zones *gce.ZoneList) error {
			emitGceLatency("zones", "list_page", zones, nil, lastRequestStart)
			for _, zone := range zones.Items {
				availableCpuPlatforms[zone.Name] = zone.AvailableCpuPlatforms
			}
			lastRequestStart = time.Now()
			return nil
		})
	emitGceLatency("zones", "list", nil, err, start)
	if err != nil {
		emitGceLatency("zones", "list_page", nil, err, lastRequestStart)
		return nil, err
	}
	return availableCpuPlatforms, nil
}

func (client *autoscalingGceClientV1) FetchAvailableDiskTypes(zone string) ([]string, error) {
	start := time.Now()
	lastRequestStart := start
	availableDiskTypes := []string{}

	req := client.gceService.DiskTypes.List(client.projectId, zone)
	err := req.Pages(context.TODO(), func(page *gce.DiskTypeList) error {
		emitGceLatency("disk_types", "list_page", page, nil, lastRequestStart)
		for _, diskType := range page.Items {
			availableDiskTypes = append(availableDiskTypes, diskType.Name)
		}
		lastRequestStart = time.Now()
		return nil
	})
	emitGceLatency("disk_types", "list", nil, err, start)
	if err != nil {
		emitGceLatency("disk_types", "list_page", nil, err, lastRequestStart)
		return nil, err
	}

	return availableDiskTypes, nil
}

func (client *autoscalingGceClientV1) FetchMigTemplateName(ctx context.Context, migRef GceRef) (InstanceTemplateName, error) {
	igm, err := client.FetchMig(ctx, migRef)
	if err != nil {
		return InstanceTemplateName{}, err
	}
	return InstanceTemplateNameFromUrl(igm.InstanceTemplate)
}

func (client *autoscalingGceClientV1) FetchMigTemplate(ctx context.Context, migRef GceRef, templateName string, regional bool) (*gce.InstanceTemplate, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, client.operationPerCallTimeout)
	defer cancel()
	if regional {
		zoneHyphenIndex := strings.LastIndex(migRef.Zone, "-")
		region := migRef.Zone[:zoneHyphenIndex]
		registerRequest("region_instance_templates", "get")
		tmpl, err := client.gceService.RegionInstanceTemplates.Get(migRef.Project, region, templateName).Context(ctx).Do()
		emitGceLatency("region_instance_templates", "get", tmpl, err, start)
		return tmpl, err
	}
	registerRequest("instance_templates", "get")
	tmpl, err := client.gceService.InstanceTemplates.Get(migRef.Project, templateName).Context(ctx).Do()
	emitGceLatency("instance_templates", "get", tmpl, err, start)
	return tmpl, err
}

func (client *autoscalingGceClientV1) FetchMigsWithName(ctx context.Context, zone string, name *regexp.Regexp) ([]string, error) {
	logger := klog.FromContext(ctx)
	start := time.Now()
	lastRequestStart := start
	filter := fmt.Sprintf("name eq %s", name)
	links := make([]string, 0)
	registerRequest("instance_groups", "list")
	req := client.gceService.InstanceGroups.List(client.projectId, zone).Filter(filter)
	err := req.Pages(ctx, func(page *gce.InstanceGroupList) error {
		emitGceLatency("instance_groups", "list_page", page, nil, lastRequestStart)
		for _, ig := range page.Items {
			links = append(links, ig.SelfLink)
			logger.V(3).Info("Found managed instance group matching regexp", "migName", ig.Name, "regexp", name)
		}
		lastRequestStart = time.Now()
		return nil
	})
	emitGceLatency("instance_groups", "list", nil, err, start)
	if err != nil {
		emitGceLatency("instance_groups", "list_page", nil, err, lastRequestStart)
		return nil, fmt.Errorf("cannot list managed instance groups: %v", err)
	}
	return links, nil
}

func (client *autoscalingGceClientV1) FetchReservations() ([]*gce.Reservation, error) {
	return client.FetchReservationsInProject(client.projectId)
}

func (client *autoscalingGceClientV1) FetchReservationsInProject(projectId string) ([]*gce.Reservation, error) {
	start := time.Now()
	lastRequestStart := start
	reservations := make([]*gce.Reservation, 0)
	call := client.gceService.Reservations.AggregatedList(projectId)
	err := call.Pages(context.TODO(), func(ls *gce.ReservationAggregatedList) error {
		emitGceLatency("reservations", "aggregated_list_page", ls, nil, lastRequestStart)
		for _, items := range ls.Items {
			reservations = append(reservations, items.Reservations...)
		}
		lastRequestStart = time.Now()
		return nil
	})
	emitGceLatency("reservations", "aggregated_list", nil, err, start)
	if err != nil {
		emitGceLatency("reservations", "aggregated_list_page", nil, err, lastRequestStart)
	}
	return reservations, err
}
