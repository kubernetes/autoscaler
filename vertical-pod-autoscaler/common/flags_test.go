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

package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIgnoredNamespaces(t *testing.T) {
	testCases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "empty string is ignored",
			input: "",
			want:  nil,
		},
		{
			name:  "single namespace",
			input: "foo",
			want:  []string{"foo"},
		},
		{
			name:  "multiple namespaces",
			input: "foo,bar",
			want:  []string{"foo", "bar"},
		},
		{
			name:  "whitespace gets trimmed",
			input: " foo , bar\n",
			want:  []string{"foo", "bar"},
		},
		{
			name:  "empty entries are ignored",
			input: "foo,,bar,",
			want:  []string{"foo", "bar"},
		},
		{
			name:  "whitespaces only are ignored",
			input: " , ,",
			want:  nil,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cf := &CommonFlags{IgnoredVpaObjectNamespaces: tc.input}
			assert.Equal(t, tc.want, cf.IgnoredNamespaces())
		})
	}
}

func TestParseVpaObjectNamespaces(t *testing.T) {
	testCases := []struct {
		name    string
		input   string
		want    []string
		wantErr bool
	}{
		{name: "empty means all", input: "", want: []string{""}},
		{name: "single", input: "ns1", want: []string{"ns1"}},
		{name: "several", input: "ns1,ns2", want: []string{"ns1", "ns2"}},
		{name: "spaces around entries", input: " ns1 , ns2 ", want: []string{"ns1", "ns2"}},
		{name: "whitespace only", input: " ", wantErr: true},
		{name: "empty entry", input: "ns1,,ns2", want: []string{"ns1", "ns2"}, wantErr: true},
		{name: "trailing comma", input: "ns1,", want: []string{"ns1"}, wantErr: true},
		{name: "uppercase", input: "Ns1", wantErr: true},
		{name: "underscore", input: "ns_1", wantErr: true},
		{name: "duplicate", input: "ns1,ns1", want: []string{"ns1"}, wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseVpaObjectNamespaces(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if tc.want == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestVpaObjectNamespacesUnvalidated(t *testing.T) {
	testCases := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "invalid entry dropped", input: "ns1,BAD", want: []string{"ns1"}},
		{name: "only invalid entries means all", input: "BAD", want: []string{""}},
		{name: "empty means all", input: "", want: []string{""}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cf := CommonFlags{VpaObjectNamespace: tc.input}
			assert.Equal(t, tc.want, cf.VpaObjectNamespaces())
		})
	}
}

func TestAllNamespaces(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		want       bool
	}{
		{name: "nil", namespaces: nil, want: true},
		{name: "empty string entry", namespaces: []string{""}, want: true},
		{name: "one namespace", namespaces: []string{"a"}, want: false},
		{name: "two namespaces", namespaces: []string{"a", "b"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AllNamespaces(tc.namespaces))
		})
	}
}
