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
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateLabelLength(t *testing.T) {
	t.Parallel()

	path := field.NewPath("metadata").Child("name")

	const minLength, maxLength = 3, 32

	t.Run("within range accepts the name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("example", minLength, maxLength, path)
		assert.Nil(t, err)
	})

	t.Run("out of range rejects the name", func(t *testing.T) {
		t.Parallel()
		err := validateLabelLength("ab", minLength, maxLength, path)
		assert.NotNil(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLength, maxLength))
	})
}
