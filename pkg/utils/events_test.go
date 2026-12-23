/*
Copyright 2026 The Kubernetes Authors.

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

package utils

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
)

func TestTruncatingEventRecorder(t *testing.T) {
	// An admission webhook or ValidatingAdmissionPolicy that denies the worker
	// statefulset can return a message well over 1 KiB.
	denial := apierrors.NewForbidden(appsv1.Resource("statefulsets"), "test-lws-0", errors.New(
		"admission webhook \"validate.kyverno.svc-fail\" denied the request: "+
			strings.Repeat("restricted: containers must not run as root and must drop ALL capabilities; ", 30)))
	longFormat := "Failed to create worker statefulset for leader pod %s: %v"
	longNote := "Failed to create worker statefulset for leader pod test-lws-0: " + denial.Error()

	testCases := []struct {
		name   string
		format string
		args   []interface{}
		want   string
	}{
		{
			name:   "a short note is formatted and recorded unchanged",
			format: "Created worker statefulset for leader pod %s",
			args:   []interface{}{"test-lws-0"},
			want:   "Created worker statefulset for leader pod test-lws-0",
		},
		{
			name:   "error text with a percent sign is recorded verbatim",
			format: "%s",
			args:   []interface{}{"exceeded quota: 100%d used"},
			want:   "exceeded quota: 100%d used",
		},
		{
			name:   "a note at the limit is recorded unchanged",
			format: "%s",
			args:   []interface{}{strings.Repeat("a", eventNoteLengthLimit)},
			want:   strings.Repeat("a", eventNoteLengthLimit),
		},
		{
			name:   "a note built from a long admission denial is cut to the limit",
			format: longFormat,
			args:   []interface{}{"test-lws-0", denial},
			want:   longNote[:eventNoteLengthLimit-len(truncatedEventNoteSuffix)] + truncatedEventNoteSuffix,
		},
		{
			// "é" is two bytes and straddles the cut, so the cut moves back one
			// byte instead of leaving half a character.
			name:   "the cut does not split a multi-byte character",
			format: "%s",
			args:   []interface{}{strings.Repeat("a", eventNoteLengthLimit-len(truncatedEventNoteSuffix)-1) + strings.Repeat("é", 10)},
			want:   strings.Repeat("a", eventNoteLengthLimit-len(truncatedEventNoteSuffix)-1) + truncatedEventNoteSuffix,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fake := events.NewFakeRecorder(1)
			NewTruncatingEventRecorder(fake).Eventf(nil, nil, corev1.EventTypeWarning, "FailedCreate", "Create", tc.format, tc.args...)

			got := strings.TrimPrefix(<-fake.Events, corev1.EventTypeWarning+" FailedCreate ")
			if got != tc.want {
				t.Errorf("recorded note = %q, want %q", got, tc.want)
			}
			if len(got) > eventNoteLengthLimit {
				t.Errorf("recorded note is %d bytes, want at most %d: the API server rejects it and the event is lost", len(got), eventNoteLengthLimit)
			}
			if !utf8.ValidString(got) {
				t.Errorf("recorded note %q is not valid UTF-8", got)
			}
		})
	}
}
