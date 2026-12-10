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

package handlemap

import (
	"os"
	"testing"

	"github.com/Seagate/cloudfuse/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type HandleMapSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (suite *HandleMapSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
}

// mount failure test where the mount directory does not exist
func (suite *HandleMapSuite) TestNewHandle() {
	h := NewHandle("abc")
	suite.assert.NotNil(h)
	suite.assert.Equal(InvalidHandleID, h.ID)
	suite.assert.Equal("abc", h.Path)
	suite.assert.Zero(h.OptCnt.Load())
}

func (suite *HandleMapSuite) TestHandleFlags() {
	h := NewHandle("abc")
	suite.assert.NotNil(h)
	suite.assert.Equal(InvalidHandleID, h.ID)
	suite.assert.Equal("abc", h.Path)

	suite.assert.False(h.Dirty())
	suite.assert.False(h.Cached())
	suite.assert.Nil(h.GetFileObject())

	h.Flags.Set(HandleFlagDirty)
	suite.assert.True(h.Dirty())

	h.Flags.Set(HandleFlagCached)
	suite.assert.True(h.Cached())

	var f os.File
	h.SetFileObject(&f)
	suite.assert.NotNil(h.GetFileObject())
	suite.assert.Equal(h.GetFileObject(), &f)

	val, found := h.GetValue("123")
	suite.assert.False(found)
	suite.assert.Empty(val)

	h.SetValue("123", 1)
	val, found = h.GetValue("123")
	suite.assert.True(found)
	suite.assert.Equal(1, val)

	h.RemoveValue("123")
	val, found = h.GetValue("123")
	suite.assert.False(found)
	suite.assert.Empty(val)

	h.SetValue("123", 1)
	h.SetValue("456", 1)
	h.SetValue("789", 1)
	val, found = h.GetValue("123")
	suite.assert.True(found)
	suite.assert.Equal(1, val)
	h.Cleanup()

	val, found = h.GetValue("123")
	suite.assert.False(found)
	suite.assert.Empty(val)
}

func (suite *HandleMapSuite) TestDirtyHandleCount() {
	locks := common.NewLockMap()
	handle := NewHandle("file")

	handle.SetDirty(locks)
	handle.SetDirty(locks)
	suite.assert.True(handle.Dirty())
	suite.assert.Equal(uint32(1), locks.Get("file").DirtyCount())

	handle.ClearDirty(locks)
	handle.ClearDirty(locks)
	suite.assert.False(handle.Dirty())
	suite.assert.Zero(locks.Get("file").DirtyCount())
}

func (suite *HandleMapSuite) TestHandleDirtyWhileFlushing() {
	h := NewHandle("abc")
	suite.assert.False(h.Dirty())

	// Changes being uploaded are not persisted yet, so the handle is still dirty
	h.Flags.Set(HandleFlagFlushing)
	suite.assert.True(h.Dirty())

	h.Flags.Set(HandleFlagDirty)
	h.Flags.Clear(HandleFlagFlushing)
	suite.assert.True(h.Dirty())

	h.Flags.Clear(HandleFlagDirty)
	suite.assert.False(h.Dirty())
}

func (suite *HandleMapSuite) TestDirtyHandleCountWhileFlushing() {
	locks := common.NewLockMap()
	handle := NewHandle("file")
	flock := locks.Get("file")

	// successful flush with no writes in between
	handle.SetDirty(locks)
	handle.StartFlush()
	suite.assert.True(handle.Dirty())
	suite.assert.Equal(uint32(1), flock.DirtyCount())
	handle.EndFlush(locks, true)
	suite.assert.False(handle.Dirty())
	suite.assert.Zero(flock.DirtyCount())

	// write during the flush keeps the handle dirty
	handle.SetDirty(locks)
	handle.StartFlush()
	handle.SetDirty(locks)
	suite.assert.Equal(uint32(1), flock.DirtyCount())
	handle.EndFlush(locks, true)
	suite.assert.True(handle.Dirty())
	suite.assert.False(handle.Flags.IsSet(HandleFlagFlushing))
	suite.assert.Equal(uint32(1), flock.DirtyCount())

	// failed upload keeps the handle dirty
	handle.StartFlush()
	handle.EndFlush(locks, false)
	suite.assert.True(handle.Dirty())
	suite.assert.Equal(uint32(1), flock.DirtyCount())

	handle.ClearDirty(locks)
	suite.assert.False(handle.Dirty())
	suite.assert.Zero(flock.DirtyCount())
}

func (suite *HandleMapSuite) TestHandleMap() {
	h := NewHandle("abc")
	suite.assert.NotNil(h)
	suite.assert.Equal(InvalidHandleID, h.ID)
	suite.assert.Equal("abc", h.Path)

	hmap := GetHandles()
	suite.assert.NotNil(hmap)

	hid := Add(h)
	suite.assert.NotZero(hid)
	suite.assert.Equal(h.ID, hid)

	nh, found := Load(hid)
	suite.assert.True(found)
	suite.assert.Equal(nh, h)

	nh, found = Load(123)
	suite.assert.False(found)
	suite.assert.Nil(nh)

	Delete(hid)
	nh, found = Load(hid)
	suite.assert.False(found)
	suite.assert.Nil(nh)

	suite.assert.Nil(h.CacheObj)
	CreateCacheObject(1, h)
	suite.assert.NotNil(h.CacheObj)

	nh = Store(123, "abc", 0)
	suite.assert.NotNil(nh)
	suite.assert.Nil(nh.CacheObj)
}
func TestUnMountCommand(t *testing.T) {
	suite.Run(t, new(HandleMapSuite))
}
