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
