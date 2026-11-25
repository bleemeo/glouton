// Copyright 2015-2026 Bleemeo
//
// bleemeo.com an infrastructure monitoring solution in the Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logprocessing

import (
	"context"
	"errors"

	"go.opentelemetry.io/collector/pdata/plog"
)

type logChunker struct {
	maxChunkSize int
	marshaller   plog.ProtoMarshaler
	pushLogsFn   func(context.Context, []byte) error
}

// push sends ld with pushLogsFn, split in halves until each part is at most maxChunkSize bytes
// or holds a single record.
// The records are moved from ld to the parts, so ld must not be used after push.
func (lc logChunker) push(ctx context.Context, ld plog.Logs) error {
	if ld.LogRecordCount() > 1 && lc.marshaller.LogsSize(ld) > lc.maxChunkSize {
		half1, half2 := lc.split(ld)

		return errors.Join(lc.push(ctx, half1), lc.push(ctx, half2))
	}

	b, err := lc.marshaller.MarshalLogs(ld)
	if err != nil {
		return err
	}

	return lc.pushLogsFn(ctx, b)
}

// split moves the records of ld to two plog.Logs, the first one holding the first half of the records
// and the second one the others. Resources without records are dropped.
// Whole resources and scopes are moved; only the resource and scope that hold records of both halves
// are copied, and the records of the smaller part of that scope are moved one by one.
func (lc logChunker) split(ld plog.Logs) (plog.Logs, plog.Logs) {
	firstCount := ld.LogRecordCount() / 2

	firstHalf := plog.NewLogs()
	secondHalf := plog.NewLogs()

	for _, resourceLogs := range ld.ResourceLogs().All() {
		count := resourceRecordCount(resourceLogs)

		switch {
		case count == 0:
		case firstCount == 0:
			resourceLogs.MoveTo(secondHalf.ResourceLogs().AppendEmpty())
		case count <= firstCount:
			resourceLogs.MoveTo(firstHalf.ResourceLogs().AppendEmpty())

			firstCount -= count
		default:
			firstResourceLogs := firstHalf.ResourceLogs().AppendEmpty()
			copyResourceLogsHeader(resourceLogs, firstResourceLogs)

			splitResourceLogs(resourceLogs, firstResourceLogs, firstCount)

			resourceLogs.MoveTo(secondHalf.ResourceLogs().AppendEmpty())

			firstCount = 0
		}
	}

	return firstHalf, secondHalf
}

// splitResourceLogs moves the scopes holding the first firstCount records of src to dst.
// src keeps the other records.
func splitResourceLogs(src, dst plog.ResourceLogs, firstCount int) {
	for _, scopeLogs := range src.ScopeLogs().All() {
		count := scopeLogs.LogRecords().Len()

		switch {
		case count == 0 || firstCount == 0:
		case count <= firstCount:
			scopeLogs.MoveTo(dst.ScopeLogs().AppendEmpty())

			firstCount -= count
		default:
			splitScopeLogs(scopeLogs, dst.ScopeLogs().AppendEmpty(), firstCount)

			firstCount = 0
		}
	}

	src.ScopeLogs().RemoveIf(func(scopeLogs plog.ScopeLogs) bool {
		return scopeLogs.LogRecords().Len() == 0
	})
}

// splitScopeLogs moves the first firstCount records of src to dst, which must be empty.
// src keeps the other records. Both end up with the scope of src.
func splitScopeLogs(src, dst plog.ScopeLogs, firstCount int) {
	count := src.LogRecords().Len()

	if firstCount <= count-firstCount {
		copyScopeLogsHeader(src, dst)
		moveRecords(src.LogRecords(), dst.LogRecords(), 0, firstCount)

		return
	}

	src.MoveTo(dst)
	copyScopeLogsHeader(dst, src)
	moveRecords(dst.LogRecords(), src.LogRecords(), firstCount, count)
}

// moveRecords moves the records of src from index start (included) to end (excluded) to the end of dst.
func moveRecords(src, dst plog.LogRecordSlice, start, end int) {
	idx := 0

	src.RemoveIf(func(record plog.LogRecord) bool {
		move := idx >= start && idx < end
		idx++

		if move {
			record.MoveTo(dst.AppendEmpty())
		}

		return move
	})
}

func resourceRecordCount(resourceLogs plog.ResourceLogs) int {
	count := 0

	for _, scopeLogs := range resourceLogs.ScopeLogs().All() {
		count += scopeLogs.LogRecords().Len()
	}

	return count
}

func copyResourceLogsHeader(src, dst plog.ResourceLogs) {
	src.Resource().CopyTo(dst.Resource())
	dst.SetSchemaUrl(src.SchemaUrl())
}

func copyScopeLogsHeader(src, dst plog.ScopeLogs) {
	src.Scope().CopyTo(dst.Scope())
	dst.SetSchemaUrl(src.SchemaUrl())
}
