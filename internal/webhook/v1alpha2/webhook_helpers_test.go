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
	"fmt"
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
		err := validateLabelLength(midLengthName, minLabelLength, maxLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLabelLength, maxLabelLength))
	})

	t.Run("linode machine max length accepts the same name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(midLengthName, minLabelLength, maxLinodeMachineLabelLength, path)
		assert.Nil(t, err)
	})

	t.Run("linode machine max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(strings.Repeat("a", 65), minLabelLength, maxLinodeMachineLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLabelLength, maxLinodeMachineLabelLength))
	})

	t.Run("default min length rejects a name shorter than it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("ab", minLabelLength, maxLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLabelLength, maxLabelLength))
	})

	t.Run("linode vpc min length accepts a single character name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("a", minLinodeVPCLabelLength, maxLinodeVPCLabelLength, path)
		assert.Nil(t, err)
	})

	t.Run("linode vpc min length rejects an empty name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("", minLinodeVPCLabelLength, maxLinodeVPCLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodeVPCLabelLength, maxLinodeVPCLabelLength))
	})

	t.Run("linode vpc max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(strings.Repeat("a", 65), minLinodeVPCLabelLength, maxLinodeVPCLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodeVPCLabelLength, maxLinodeVPCLabelLength))
	})

	t.Run("linode placement group min length accepts a single character name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("a", minLinodePlacementGroupLabelLength, maxLinodePlacementGroupLabelLength, path)
		assert.Nil(t, err)
	})

	t.Run("linode placement group min length rejects an empty name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("", minLinodePlacementGroupLabelLength, maxLinodePlacementGroupLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodePlacementGroupLabelLength, maxLinodePlacementGroupLabelLength))
	})

	t.Run("linode placement group max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(strings.Repeat("a", 65), minLinodePlacementGroupLabelLength, maxLinodePlacementGroupLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodePlacementGroupLabelLength, maxLinodePlacementGroupLabelLength))
	})

	t.Run("linode object storage bucket max length accepts a name within it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(midLengthName, minLabelLength, maxLinodeObjectStorageBucketLabelLength, path)
		assert.Nil(t, err)
	})

	t.Run("linode object storage bucket max length rejects a name that exceeds it", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength(strings.Repeat("a", 64), minLabelLength, maxLinodeObjectStorageBucketLabelLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLabelLength, maxLinodeObjectStorageBucketLabelLength))
	})
}
