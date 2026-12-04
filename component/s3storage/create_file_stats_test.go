/*
   Licensed under the MIT License <http://opensource.org/licenses/MIT>.

   Copyright © 2023-2026 Seagate Technology LLC and/or its Affiliates
   Copyright © 2020-2026 Microsoft Corporation. All rights reserved.

   Permission is hereby granted, free of charge, to any person obtaining a copy
   of this software and associated documentation files (the "Software"), to deal
   in the Software without restriction, including without limitation the rights
   to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
   copies of the Software, and to permit persons to whom the Software is
   furnished to do so, subject to the following conditions:

   The above copyright notice and this permission notice shall be included in all
   copies or substantial portions of the Software.

   THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
   IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
   FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
   AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
   LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
   OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
   SOFTWARE
*/

package s3storage

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/stats_manager"
	"github.com/stretchr/testify/assert"
)

// fakeCreateFileConn records CreateFile calls and fails them with createErr when it is set.
type fakeCreateFileConn struct {
	S3Connection
	createErr error
	created   []string
}

func (f *fakeCreateFileConn) CreateFile(
	_ context.Context,
	name string,
	mode os.FileMode,
) error {
	f.created = append(f.created, name)
	return f.createErr
}

func TestCreateFileUpdatesStats(t *testing.T) {
	tests := []struct {
		name      string
		createErr error
		wantCount any
	}{
		{name: "success", wantCount: int64(1)},
		{name: "create error", createErr: errors.New("failed to create file")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stats_manager.EnableForTest(t)
			prev := s3StatsCollector
			s3StatsCollector = stats_manager.NewStatsCollector(compName)
			t.Cleanup(func() { s3StatsCollector = prev })

			conn := &fakeCreateFileConn{createErr: tt.createErr}
			s3 := &S3Storage{Storage: conn, ctx: context.Background()}

			handle, err := s3.CreateFile(internal.CreateFileOptions{Name: "file", Mode: 0644})
			if tt.createErr != nil {
				assert.ErrorIs(t, err, tt.createErr)
				assert.Nil(t, handle)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, handle)
			}
			assert.Equal(t, []string{"file"}, conn.created)

			stats := s3StatsCollector.StopAndGetStats()
			assert.Equal(t, tt.wantCount, stats[createFile])
		})
	}
}
