package huaweicloud

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	huaweicloudsdkecsmodel "k8s.io/autoscaler/cluster-autoscaler/cloudprovider/huaweicloud/huaweicloud-sdk-go-v3/services/ecs/v2/model"
)

// fakeFlavorClient answers ListFlavors by flavor ID and records the requested
// IDs so tests can assert the order candidates are tried in.
type fakeFlavorClient struct {
	calls []string
	byID  map[string][]huaweicloudsdkecsmodel.Flavor
	errs  map[string]error
}

func (f *fakeFlavorClient) list(opts *huaweicloudsdkecsmodel.ListFlavorsRequest) (*huaweicloudsdkecsmodel.ListFlavorsResponse, error) {
	id := ""
	if opts.FlavorId != nil {
		id = *opts.FlavorId
	}
	f.calls = append(f.calls, id)
	if err, ok := f.errs[id]; ok {
		return nil, err
	}
	flavors := f.byID[id]
	return &huaweicloudsdkecsmodel.ListFlavorsResponse{Flavors: &flavors}, nil
}

func testFlavor(id string) huaweicloudsdkecsmodel.Flavor {
	return huaweicloudsdkecsmodel.Flavor{Id: id, Name: id, Vcpus: "4", Ram: 8192}
}

func TestGetFlavorFrom_MultipleFlavorsUseRefOrder(t *testing.T) {
	fake := &fakeFlavorClient{byID: map[string][]huaweicloudsdkecsmodel.Flavor{
		"c7.large.2":  {testFlavor("c7.large.2")},
		"c7.xlarge.2": {testFlavor("c7.xlarge.2")},
	}}
	got, err := getFlavorFrom("c7.large.2,c7.xlarge.2", "az1", fake.list)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Id != "c7.large.2" {
		t.Errorf("flavor = %q, want %q (first entry of flavorRef)", got.Id, "c7.large.2")
	}
	if want := []string{"c7.large.2"}; !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls = %v, want %v", fake.calls, want)
	}
}

func TestGetFlavorFrom_FallsBackToLaterCandidate(t *testing.T) {
	fake := &fakeFlavorClient{byID: map[string][]huaweicloudsdkecsmodel.Flavor{
		"c7.xlarge.2": {testFlavor("c7.xlarge.2")},
	}}
	got, err := getFlavorFrom("c7.large.2,c7.xlarge.2", "az1", fake.list)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Id != "c7.xlarge.2" {
		t.Errorf("flavor = %q, want %q", got.Id, "c7.xlarge.2")
	}
	if want := []string{"c7.large.2", "c7.xlarge.2"}; !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls = %v, want %v", fake.calls, want)
	}
}

func TestGetFlavorFrom_NotFound(t *testing.T) {
	fake := &fakeFlavorClient{}
	_, err := getFlavorFrom("missing", "az1", fake.list)
	if !errors.Is(err, errFlavorNotFound) {
		t.Fatalf("error = %v, want errFlavorNotFound", err)
	}
}

func TestGetFlavorFrom_APIErrorIsReported(t *testing.T) {
	boom := errors.New("boom")
	fake := &fakeFlavorClient{errs: map[string]error{"c7.large.2": boom}}
	_, err := getFlavorFrom("c7.large.2", "az1", fake.list)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if errors.Is(err, errFlavorNotFound) {
		t.Fatalf("API error must not be reported as not found: %v", err)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want it to wrap the API error", err)
	}
}

func TestGetFlavorFrom_APIErrorThenHit(t *testing.T) {
	fake := &fakeFlavorClient{
		errs: map[string]error{"c7.large.2": errors.New("throttled")},
		byID: map[string][]huaweicloudsdkecsmodel.Flavor{"c7.xlarge.2": {testFlavor("c7.xlarge.2")}},
	}
	got, err := getFlavorFrom("c7.large.2,c7.xlarge.2", "az1", fake.list)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Id != "c7.xlarge.2" {
		t.Errorf("flavor = %q, want %q", got.Id, "c7.xlarge.2")
	}
}

func TestGetFlavorFrom_IgnoresUnexpectedResponse(t *testing.T) {
	fake := &fakeFlavorClient{byID: map[string][]huaweicloudsdkecsmodel.Flavor{
		"c7.large.2": {testFlavor("something-else")},
	}}
	_, err := getFlavorFrom("c7.large.2", "az1", fake.list)
	if !errors.Is(err, errFlavorNotFound) {
		t.Fatalf("error = %v, want errFlavorNotFound when the API ignores the filter", err)
	}
}

func TestGetFlavorFrom_TrimsWhitespace(t *testing.T) {
	fake := &fakeFlavorClient{byID: map[string][]huaweicloudsdkecsmodel.Flavor{
		"c7.xlarge.2": {testFlavor("c7.xlarge.2")},
	}}
	got, err := getFlavorFrom(" c7.large.2 , , c7.xlarge.2 ", "az1", fake.list)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Id != "c7.xlarge.2" {
		t.Errorf("flavor = %q, want %q", got.Id, "c7.xlarge.2")
	}
	if want := []string{"c7.large.2", "c7.xlarge.2"}; !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls = %v, want %v", fake.calls, want)
	}
}

func TestGetFlavorFrom_NilResponse(t *testing.T) {
	fn := func(*huaweicloudsdkecsmodel.ListFlavorsRequest) (*huaweicloudsdkecsmodel.ListFlavorsResponse, error) {
		return nil, nil
	}
	if _, err := getFlavorFrom("c7.large.2", "az1", fn); !errors.Is(err, errFlavorNotFound) {
		t.Fatalf("error = %v, want errFlavorNotFound", err)
	}
}
