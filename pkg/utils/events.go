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
	"fmt"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

const (
	// eventNoteLengthLimit is a local copy of NoteLengthLimit in
	// k8s.io/kubernetes/pkg/apis/core/validation. The API server rejects an
	// events.k8s.io/v1 Event whose note is longer than this.
	eventNoteLengthLimit = 1024
	// truncatedEventNoteSuffix marks a note that was cut to fit the limit,
	// the same way kube-scheduler marks truncated FailedScheduling notes.
	truncatedEventNoteSuffix = " ..."
)

// NewTruncatingEventRecorder wraps recorder so that every note fits the length
// the API server accepts. Notes are often built from API or admission errors,
// and without truncation a long error makes the API server reject the event,
// so it is lost.
func NewTruncatingEventRecorder(recorder events.EventRecorder) events.EventRecorder {
	return truncatingEventRecorder{EventRecorder: recorder}
}

type truncatingEventRecorder struct {
	events.EventRecorder
}

func (r truncatingEventRecorder) Eventf(regarding runtime.Object, related runtime.Object, eventtype, reason, action, note string, args ...interface{}) {
	r.EventRecorder.Eventf(regarding, related, eventtype, reason, action, "%s", truncateEventNote(fmt.Sprintf(note, args...)))
}

// truncateEventNote cuts note to eventNoteLengthLimit bytes, ending it with
// truncatedEventNoteSuffix and never splitting a UTF-8 character.
func truncateEventNote(note string) string {
	if len(note) <= eventNoteLengthLimit {
		return note
	}
	cut := eventNoteLengthLimit - len(truncatedEventNoteSuffix)
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + truncatedEventNoteSuffix
}
