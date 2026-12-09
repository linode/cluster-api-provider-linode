/*
Copyright 2023 Akamai Technologies, Inc.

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

package v1alpha2

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateLabelLength(t *testing.T) {
	t.Parallel()

	path := field.NewPath("metadata").Child("name")
	// 40 characters: too long for the default 32-char limit, but within LinodeMachine's 64-char limit.
	midLengthName := strings.Repeat("a", 40)

	t.Run("default max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(midLengthName, maxLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, labelLengthDetail)
	})

	t.Run("linode machine max length accepts the same name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(midLengthName, maxLinodeMachineLabelLength, path)
		assert.Nil(t, err)
	})

	t.Run("linode machine max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(strings.Repeat("a", 65), maxLinodeMachineLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, linodeMachineLabelLengthDetail)
	})
}
