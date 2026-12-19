/*
   Licensed under the MIT License <http://opensource.org/licenses/MIT>.

   Copyright © 2026 Seagate Technology LLC and/or its Affiliates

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

package tiered_storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/component/loopback"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/handlemap"
	"go.uber.org/mock/gomock"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

var home_dir, _ = os.UserHomeDir()

type tieredStorageTestSuite struct {
	suite.Suite
	assert            *assert.Assertions
	tieredStorage     *TieredStorage
	loopback          internal.Component
	tier_path         string // uses os.Separator (filepath.Join)
	fake_storage_path string // uses os.Separator (filepath.Join)
	useMock           bool
	mockCtrl          *gomock.Controller
	mock              *internal.MockComponent
}

func newLoopbackFS() internal.Component {
	loopback := loopback.NewLoopbackFSComponent()
	_ = loopback.Configure(true)
	return loopback
}

func newTestTieredStorage(next internal.Component) *TieredStorage {

	tieredStorage := NewTieredStorageComponent()
	tieredStorage.SetNextComponent(next)
	err := tieredStorage.Configure(true)
	if err != nil {
		panic(fmt.Sprintf("Unable to configure tiered storage: %v", err))
	}
	return tieredStorage.(*TieredStorage)
}

func randomString(length int) string {
	b := make([]byte, length)
	_, err := rand.Read(b)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)[:length]
}

func (suite *tieredStorageTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic(fmt.Sprintf("Unable to set silent logger as default: %v", err))
	}
	rand := randomString(8)
	suite.tier_path = filepath.Join(home_dir, "tiered_storage"+rand)
	suite.fake_storage_path = filepath.Join(home_dir, "fake_storage"+rand)
	defaultConfig := fmt.Sprintf(
		"tiered_storage:\n  path: %s\n  max-size-mb: 1.0\n  min-age-sec: 0\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.tier_path,
		suite.fake_storage_path,
	)
	suite.useMock = false
	log.Debug("%s", defaultConfig)

	// Delete the temp directories created
	err = os.RemoveAll(suite.tier_path)
	if err != nil {
		fmt.Printf(
			"tieredStorageTestSuite::SetupTest : os.RemoveAll(%s) failed [%v]\n",
			suite.tier_path,
			err,
		)
	}
	err = os.RemoveAll(suite.fake_storage_path)
	if err != nil {
		fmt.Printf(
			"tieredStorageTestSuite::SetupTest : os.RemoveAll(%s) failed [%v]\n",
			suite.fake_storage_path,
			err,
		)
	}
	suite.setupTestHelper(defaultConfig)
}

func (suite *tieredStorageTestSuite) setupTestHelper(configuration string) {
	suite.assert = assert.New(suite.T())

	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	if suite.useMock {
		suite.mockCtrl = gomock.NewController(suite.T())
		suite.mock = internal.NewMockComponent(suite.mockCtrl)
		suite.tieredStorage = newTestTieredStorage(suite.mock)
		// always simulate being offline
		suite.mock.EXPECT().CloudConnected().AnyTimes().Return(false)
	} else {
		suite.loopback = newLoopbackFS()
		suite.tieredStorage = newTestTieredStorage(suite.loopback)
		err = suite.loopback.Start(context.Background())
		suite.assert.NoError(err)
	}
	err = suite.tieredStorage.Start(context.Background())
	if err != nil {
		panic(fmt.Sprintf("Unable to start tiered storage [%s]", err.Error()))
	}

}

func (suite *tieredStorageTestSuite) cleanupTest() {
	err := suite.tieredStorage.Stop()
	if err != nil {
		panic(fmt.Sprintf("Unable to stop tiered storage [%s]", err.Error()))
	}
	if suite.useMock {
		suite.mockCtrl.Finish()
	} else {
		err = suite.loopback.Stop()
		suite.assert.NoError(err)
	}

	// Delete the temp directories created
	err = os.RemoveAll(suite.tier_path)
	suite.assert.NoError(err)
	err = os.RemoveAll(suite.fake_storage_path)
	suite.assert.NoError(err)
}

// localFile returns where the component keeps a local-owned file.
func (suite *tieredStorageTestSuite) localFile(name string) string {
	return filepath.Join(suite.tier_path, localDirName, filepath.FromSlash(name))
}

// cacheFile returns where the component keeps an open cloud-owned file.
func (suite *tieredStorageTestSuite) cacheFile(name string) string {
	return filepath.Join(suite.tier_path, cacheDirName, filepath.FromSlash(name))
}

//Testing OpenFile

func (suite *tieredStorageTestSuite) TestOpenFileCloud() {
	defer suite.cleanupTest()
	path := "file7"

	//put file in cloud
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	//open file through tiered storage, should succeed and return a handle with correct path
	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{
			Name:  path,
			Flags: os.O_RDWR,
			Mode:  0666,
		},
	)
	suite.Require().NoError(err)
	suite.assert.Equal(path, handle.Path)

	// Cloud files are opened lazily: nothing is downloaded until first access.
	flock := suite.tieredStorage.fileLocks.Get(path)
	suite.assert.True(flock.LazyOpen)
	suite.assert.EqualValues(1, flock.Count())
	suite.assert.False(openCompleted(handle))
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.Require().
		NoError(suite.tieredStorage.FlushFile(internal.FlushFileOptions{Handle: handle}))
	suite.assert.NoFileExists(suite.cacheFile(path))

	// Cloud files are downloaded into cache/, not local/.
	output := make([]byte, len(testData))
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Data: output},
	)
	suite.Require().NoError(err)
	suite.assert.Equal(testData, string(output))
	suite.assert.False(flock.LazyOpen)
	suite.assert.True(suite.tieredStorage.onCacheCopy(handle))
	suite.assert.FileExists(suite.cacheFile(path))
	suite.assert.NoFileExists(suite.localFile(path))

	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	suite.assert.NoFileExists(suite.cacheFile(path))
}

func (suite *tieredStorageTestSuite) TestLazyOpenReleaseWithoutAccess() {
	defer suite.cleanupTest()
	const path = "lazy-unread"
	suite.writeCloudFile(path, "cloud data")
	used := suite.tieredStorage.diskUsage.Used()

	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	flock := suite.tieredStorage.fileLocks.Get(path)
	suite.assert.False(flock.LazyOpen)
	suite.assert.Zero(flock.Count())
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.assert.Equal(used, suite.tieredStorage.diskUsage.Used())
}

// A lazy handle has no data, so deleting its file before first access makes the access fail.
func (suite *tieredStorageTestSuite) TestLazyHandleFailsAfterDelete() {
	defer suite.cleanupTest()
	const path = "lazy-deleted"
	suite.writeCloudFile(path, "cloud data")

	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.tieredStorage.DeleteFile(internal.DeleteFileOptions{Name: path}))
	suite.assert.False(suite.tieredStorage.fileLocks.Get(path).LazyOpen)

	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Data: make([]byte, 4)},
	)
	suite.assert.Error(err)
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

func (suite *tieredStorageTestSuite) TestRenameDirMovesLazyHandle() {
	defer suite.cleanupTest()

	suite.writeCloudFile("src/lazy", "cloud")
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "src/lazy", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	handlemap.Add(handle)

	suite.Require().
		NoError(suite.tieredStorage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"}))
	suite.assert.Equal("dst/lazy", handle.Path)
	suite.assert.True(suite.tieredStorage.fileLocks.Get("dst/lazy").LazyOpen)
	suite.assert.False(suite.tieredStorage.fileLocks.Get("src/lazy").LazyOpen)

	buffer := make([]byte, len("cloud"))
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Data: buffer},
	)
	suite.Require().NoError(err)
	suite.assert.Equal("cloud", string(buffer))
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

// openCached opens a file and completes any lazy open, so a cloud file has a cache/ copy.
func (suite *tieredStorageTestSuite) openCached(
	options internal.OpenFileOptions,
) (*handlemap.Handle, error) {
	handle, err := suite.tieredStorage.OpenFile(options)
	if err != nil {
		return nil, err
	}
	return handle, suite.tieredStorage.completeOpen(handle)
}

func (suite *tieredStorageTestSuite) TestOpenFileLocal() {
	defer suite.cleanupTest()
	path := "file8"
	_, err := suite.tieredStorage.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.Require().NoError(err)

	handle, err := suite.tieredStorage.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())
	suite.assert.FileExists(suite.localFile(path))
}

func (suite *tieredStorageTestSuite) TestOpenFileOCreate() {
	defer suite.cleanupTest()
	path := "file9"
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_CREATE, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.True(handle.Dirty())
	suite.assert.FileExists(suite.localFile(path))
}

func (suite *tieredStorageTestSuite) TestOpenFileOCreateExistsLocal() {
	defer suite.cleanupTest()
	path := "file10"
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: path, Mode: 0777},
	)
	suite.Require().NoError(err)
	testData := "test data"
	data := []byte(testData)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.Require().NoError(err)
	err = suite.tieredStorage.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.Require().NoError(err)

	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_CREATE, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())
	suite.assert.FileExists(suite.localFile(path))
	//Make sure data didn't get modified
	d, err := os.ReadFile(suite.localFile(path))
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *tieredStorageTestSuite) TestOpenFileOCreateExistsCloud() {
	defer suite.cleanupTest()
	path := "file11"

	//put file in cloud
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	//open file through tiered storage, should succeed and return a handle with correct path
	handle, err = suite.openCached(
		internal.OpenFileOptions{
			Name:  path,
			Flags: os.O_CREATE,
			Mode:  0777,
		},
	)
	suite.Require().NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.True(suite.tieredStorage.onCacheCopy(handle))

	// Cloud files are downloaded into cache/, not local/.
	suite.assert.FileExists(suite.cacheFile(path))
	suite.assert.NoFileExists(suite.localFile(path))
}

//Testing WriteFile

func (suite *tieredStorageTestSuite) TestWriteFile() {
	defer suite.cleanupTest()
	path := "file11"
	handle, _ := suite.tieredStorage.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	handle.Flags.Clear(
		handlemap.HandleFlagDirty,
	) // Technically create file will mark it as dirty, we just want to check write file updates the dirty flag, so temporarily set this to false
	testData := "test data"
	data := []byte(testData)
	length, err := suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)

	suite.assert.NoError(err)
	suite.assert.Equal(len(data), length)
	// Check that the local cache updated with data
	d, _ := os.ReadFile(suite.localFile(path))
	suite.assert.Equal(data, d)
	suite.assert.True(handle.Dirty())
}

func (suite *tieredStorageTestSuite) TestWriteFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file20"
	//bad handle
	handle := handlemap.NewHandle(file)
	bytesWrittength, err := suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle},
	)
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, bytesWrittength)
}

// Testing Create File
func (suite *tieredStorageTestSuite) TestCreateFile() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file12"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.tieredStorage.CreateFile(options)

	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in cloud storage

	// Path should be added to local
	suite.assert.FileExists(suite.localFile(path))
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *tieredStorageTestSuite) TestCreateFileRejectsExisting() {
	defer suite.cleanupTest()

	localHandle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "local", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: localHandle}),
	)
	suite.Require().NoError(os.WriteFile(suite.cacheFile("cached"), nil, 0600))
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: "cloud", Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	for _, name := range []string{"local", "cached", "cloud"} {
		handle, err := suite.tieredStorage.CreateFile(internal.CreateFileOptions{Name: name})
		suite.assert.ErrorIs(err, syscall.EEXIST)
		suite.assert.Nil(handle)
	}
	suite.assert.NoFileExists(suite.localFile("cached"))
	suite.assert.NoFileExists(suite.localFile("cloud"))
}

func (suite *tieredStorageTestSuite) TestCreateFileCloudBestEffort() {
	suite.cleanupTest()
	suite.useMock = true
	configuration := fmt.Sprintf(
		"tiered_storage:\n  path: %s\n  max-size-mb: 1.0\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.tier_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)
	defer suite.cleanupTest()

	tests := []struct {
		name string
		err  error
	}{
		{name: "not-found", err: os.ErrNotExist},
		{name: "cloud-unavailable", err: errors.New("cloud unavailable")},
	}

	for _, test := range tests {
		suite.Run(test.name, func() {
			suite.mock.EXPECT().
				GetAttr(internal.GetAttrOptions{Name: test.name}).
				Return(nil, test.err)

			handle, err := suite.tieredStorage.CreateFile(
				internal.CreateFileOptions{Name: test.name},
			)
			suite.Require().NoError(err)
			suite.FileExists(suite.localFile(test.name))
			suite.Require().NoError(
				suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
			)
		})
	}
}

// Testing Release File
func (suite *tieredStorageTestSuite) TestReleaseDeletesCachedCopy() {
	defer suite.cleanupTest()
	const path = "dir/release-cached"
	suite.writeCloudFile(path, "cloud data")

	openRead := internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY}
	first, err := suite.openCached(openRead)
	suite.Require().NoError(err)
	second, err := suite.tieredStorage.OpenFile(openRead)
	suite.Require().NoError(err)
	used := suite.tieredStorage.diskUsage.Used()

	// The copy stays while any handle is open.
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: first}))
	suite.assert.FileExists(suite.cacheFile(path))

	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: second}))
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.assert.NoFileExists(suite.localFile(path))
	suite.assert.NotContains(lruOrder(suite.tieredStorage.policy), path)
	suite.assert.Equal(used-int64(len("cloud data")), suite.tieredStorage.diskUsage.Used())
}

func (suite *tieredStorageTestSuite) TestReadInBuffer() {
	defer suite.cleanupTest()
	// Setup
	file := "file14"

	// put file in cloud and write to it
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Must check that file by its data is actually in the cloud
	_, err = suite.tieredStorage.NextComponent().GetAttr(
		internal.GetAttrOptions{Name: file, RetrieveMetadata: true})
	suite.assert.NoError(err)

	handle, _ = suite.tieredStorage.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	length, err := suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)
}

func (suite *tieredStorageTestSuite) TestReadInBufferErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file15"
	handle := handlemap.NewHandle(file)
	length, err := suite.tieredStorage.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, length)
}

func (suite *tieredStorageTestSuite) TestWriteReadDirtyState() {
	defer suite.cleanupTest()
	path := "file16"

	//put file in cloud
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	//open file through tiered storage, should succeed and return a handle with correct path
	handle, openErr := suite.openCached(
		internal.OpenFileOptions{
			Name:  path,
			Flags: os.O_RDWR,
			Mode:  0666, //random mode, since we didn't do the other stuff yet
		},
	)
	suite.assert.NoError(openErr)

	// Verify it was now downloaded to the local tiered storage cache
	suite.assert.FileExists(suite.cacheFile(path))

	//1. Write to handle
	testData := "test data"
	data := []byte(testData)
	length, err := suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), length)

	//check the handle is dirty
	suite.assert.True(handle.Dirty())

	// check the file was promoted
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.assert.FileExists(suite.localFile(path))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))

	//2. New Read Handle to same file
	handle2, openErr := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{
			Name:  path,
			Flags: os.O_RDWR,
			Mode:  0666, //random mode, since we didn't do the other stuff yet
		},
	)
	suite.assert.NoError(openErr)
	output := make([]byte, 9)
	length, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle2, Offset: 0, Data: output},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)

	//3. Release The write handle, should still be in local with a dirty handle
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.FileExists(suite.localFile(path))

	//check still dirty
	suite.assert.False(handle2.Dirty())
	suite.assert.False(handle.Dirty())

	//4. Release the read, should still be local
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle2})
	suite.assert.NoError(err)
	suite.assert.FileExists(suite.localFile(path))
}

func (suite *tieredStorageTestSuite) TestReleaseLocalToLRUQueue() {
	//Ok this next test is to essentially go through an iteration of LRU,

	//1. Initialize a local only file
	defer suite.cleanupTest()
	path := "file17"
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_CREATE, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.True(handle.Dirty())
	// File should exist in local
	suite.assert.FileExists(suite.localFile(path))

	// 2. Release this local file
	//File is local only so it shouldn't be deleted from local knowledge
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// 3. Check if its in the LRU Queue
	suite.assert.Equal(path, suite.tieredStorage.policy.head.name)
	suite.assert.Equal(path, suite.tieredStorage.policy.tail.name)

}

func (suite *tieredStorageTestSuite) TestFileUsedPromotesLocalFile() {
	defer suite.cleanupTest()

	for _, path := range []string{"first", "second"} {
		handle, err := suite.tieredStorage.CreateFile(
			internal.CreateFileOptions{Name: path, Mode: 0644},
		)
		suite.Require().NoError(err)
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
	suite.assert.Equal("first", suite.tieredStorage.policy.tail.name)
	suite.Require().NoError(suite.tieredStorage.FileUsed("first"))
	suite.assert.Equal("first", suite.tieredStorage.policy.head.name)
}

func (suite *tieredStorageTestSuite) TestReleaseReturnsCloseError() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "close-error", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(handle.GetFileObject().Close())
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.Error(err)
	queued := queued(suite.tieredStorage.policy, "close-error")
	suite.assert.True(queued)
}

func (suite *tieredStorageTestSuite) TestBlockAPIsUnsupported() {
	defer suite.cleanupTest()

	_, err := suite.tieredStorage.GetFileBlockOffsets(internal.GetFileBlockOffsetsOptions{})
	suite.assert.ErrorIs(err, syscall.ENOTSUP)
	_, err = suite.tieredStorage.GetCommittedBlockList("file")
	suite.assert.ErrorIs(err, syscall.ENOTSUP)
	suite.assert.ErrorIs(
		suite.tieredStorage.StageData(internal.StageDataOptions{}),
		syscall.ENOTSUP,
	)
	suite.assert.ErrorIs(
		suite.tieredStorage.CommitData(internal.CommitDataOptions{}),
		syscall.ENOTSUP,
	)
}

func (suite *tieredStorageTestSuite) TestReleaseToTriggerEviction() {
	defer suite.cleanupTest()

	// Ok this next test is to essentially go through an iteration of LRU,
	// 1. Initialize many local only file
	//2. Create files that exceed the 80% threshold, max set at 1MB
	data := make([]byte, 250*1024)
	path1 := "file18"
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path1, Flags: os.O_CREATE | os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path1, handle.Path)

	_, err = suite.tieredStorage.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	path2 := "file19"
	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path2, Flags: os.O_CREATE | os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path2, handle.Path)

	_, err = suite.tieredStorage.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	path3 := "file20"
	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path3, Flags: os.O_CREATE | os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path3, handle.Path)

	_, err = suite.tieredStorage.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	path4 := "file21"
	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path4, Flags: os.O_CREATE | os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path4, handle.Path)

	_, err = suite.tieredStorage.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// 3. Check if all in the LRU Queue initially
	suite.assert.Equal(path4, suite.tieredStorage.policy.head.name)
	suite.assert.Equal(path3, suite.tieredStorage.policy.head.next.name)
	suite.assert.Equal(path2, suite.tieredStorage.policy.head.next.next.name)
	suite.assert.Equal(path1, suite.tieredStorage.policy.tail.name)

	exists1 := queued(suite.tieredStorage.policy, path1)
	exists2 := queued(suite.tieredStorage.policy, path2)
	exists3 := queued(suite.tieredStorage.policy, path3)
	exists4 := queued(suite.tieredStorage.policy, path4)

	suite.assert.True(exists1)
	suite.assert.True(exists2)
	suite.assert.True(exists3)
	suite.assert.True(exists4)

	// 4. Wait for one eviction pass to drop the oldest file.
	suite.assert.Eventually(func() bool {
		exists1 := queued(suite.tieredStorage.policy, path1)
		return !exists1
	}, 2*capacityPollInterval, 10*time.Millisecond)

	// 4. Some should then be released to the cloud essentially, the ones we wrote data to
	//And the local files should be gone (uploaded and cleaned up), not in either map

	// 4a. Check state of NodeMap
	exists1 = queued(suite.tieredStorage.policy, path1)
	exists2 = queued(suite.tieredStorage.policy, path2)
	exists3 = queued(suite.tieredStorage.policy, path3)
	exists4 = queued(suite.tieredStorage.policy, path4)

	suite.assert.False(exists1)
	suite.assert.True(exists2)
	suite.assert.True(exists3)
	suite.assert.True(exists4)

	// 4c. Only the oldest file should be uploaded and removed locally.
	suite.assert.NoFileExists(suite.localFile(path1))
	suite.assert.FileExists(suite.localFile(path2))

	// 5. The evicted file must now exist in the cloud.
	_, err = suite.tieredStorage.NextComponent().GetAttr(
		internal.GetAttrOptions{Name: path1, RetrieveMetadata: true})
	suite.assert.NoError(err)

	//Validate the data matches what we have
	//It just checks if the data is preserved
	tmpFile, err := os.CreateTemp("", "cloud_verify")
	suite.assert.NoError(err)
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	// 2. Copy from the cloud (loopback) to the temporary file
	err = suite.loopback.CopyToFile(internal.CopyToFileOptions{
		Name:   path1,
		Offset: 0,
		Count:  0, // 0 usually means the whole file
		File:   tmpFile,
	})
	suite.assert.NoError(err)

	// 3. Read the data back from the temp file and verify
	dataFromCloud, err := os.ReadFile(tmpFile.Name())
	suite.assert.NoError(err)
	suite.assert.Equal(
		data,
		dataFromCloud,
		"The cloud version should match the modified local version",
	)

}

// ok we gonna do file in local, cloud, file doesn't exist
func (suite *tieredStorageTestSuite) TestDeleteFileCloud() {
	defer suite.cleanupTest()
	// Setup
	file := "file22"

	// put file in cloud and write to it
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: file, Mode: 0777},
	)
	suite.assert.NoError(err)
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	err = suite.tieredStorage.DeleteFile(internal.DeleteFileOptions{Name: file})
	suite.assert.NoError(err)

	// Path should not be in local
	suite.assert.NoFileExists(suite.localFile(file))

	//file should not exist in cloud
	_, err = suite.tieredStorage.NextComponent().GetAttr(
		internal.GetAttrOptions{Name: file, RetrieveMetadata: true})
	suite.assert.Error(err)

}

func (suite *tieredStorageTestSuite) TestDeleteFileLocal() {
	defer suite.cleanupTest()
	// Setup
	file := "file23"

	//create local file
	_, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: file, Mode: 0777},
	)
	suite.assert.NoError(err)

	err = suite.tieredStorage.DeleteFile(internal.DeleteFileOptions{Name: file})
	suite.assert.NoError(err)

	// Path should not be in local
	suite.assert.NoFileExists(suite.localFile(file))

}

func (suite *tieredStorageTestSuite) TestDeleteFileOpenCachedAndPromoted() {
	defer suite.cleanupTest()

	suite.writeCloudFile("cached", "cloud")
	cached, err := suite.openCached(
		internal.OpenFileOptions{Name: "cached", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	suite.writeCloudFile("promoted", "cloud")
	promoted, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "promoted", Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: promoted, Data: []byte("L")},
	)
	suite.Require().NoError(err)

	for _, name := range []string{"cached", "promoted"} {
		suite.Require().
			NoError(suite.tieredStorage.DeleteFile(internal.DeleteFileOptions{Name: name}))
		suite.assert.NoFileExists(suite.cacheFile(name))
		suite.assert.NoFileExists(suite.localFile(name))
		suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, name))
	}

	// Handles stay usable after delete.
	buffer := make([]byte, 5)
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: cached, Data: buffer},
	)
	suite.Require().NoError(err)
	suite.assert.Equal("cloud", string(buffer))
	for _, handle := range []*handlemap.Handle{cached, promoted} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
}

func TestDeleteFileOfflineChangesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localPath := filepath.Join(root, localDirName, "file")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0644))

	storage := &TieredStorage{tieredRoot: root, fileLocks: common.NewLockMap()}
	storage.SetNextComponent(next)
	next.EXPECT().CloudConnected().Return(false)
	next.EXPECT().GetAttr(gomock.Any()).Return(&internal.ObjAttr{}, nil)

	err := storage.DeleteFile(internal.DeleteFileOptions{Name: "file"})
	assert.ErrorIs(t, err, &common.CloudUnreachableError{})
	assert.FileExists(t, localPath)
}

func TestRenameFileOfflineChangesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localPath := filepath.Join(root, localDirName, "src")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0644))

	storage := &TieredStorage{tieredRoot: root, fileLocks: common.NewLockMap()}
	storage.SetNextComponent(next)
	next.EXPECT().CloudConnected().Return(false)
	next.EXPECT().GetAttr(gomock.Any()).Return(&internal.ObjAttr{}, nil)

	err := storage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"})
	assert.ErrorIs(t, err, &common.CloudUnreachableError{})
	assert.FileExists(t, localPath)
	assert.NoFileExists(t, filepath.Join(root, localDirName, "dst"))
}

func (suite *tieredStorageTestSuite) TestDeleteFileNotExists() {
	defer suite.cleanupTest()
	// Setup
	file := "file24"

	err := suite.tieredStorage.DeleteFile(internal.DeleteFileOptions{Name: file})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.ENOENT, err)
}

func (suite *tieredStorageTestSuite) TestFlushFile() {
	defer suite.cleanupTest()
	file := "file25"
	handle, _ := suite.tieredStorage.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	testData := "test data"
	data := []byte(testData)
	_, err := suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	err = suite.tieredStorage.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	//Verify Data is still on the disk
	d, _ := os.ReadFile(suite.localFile(file))
	suite.assert.Equal(data, d)
	//Check that handle is clean
	suite.assert.False(handle.Dirty())

}

func TestLocalPath(t *testing.T) {
	storage := &TieredStorage{tieredRoot: filepath.Join(string(os.PathSeparator), "root")}
	localRoot := filepath.Join(storage.tieredRoot, localDirName)
	absoluteName, err := filepath.Abs("file")
	require.NoError(t, err)

	tests := []struct {
		name     string
		expected string
	}{
		{name: "", expected: localRoot},
		{name: "dir/file", expected: filepath.Join(localRoot, "dir", "file")},
		{name: "../file", expected: ""},
		{name: "dir/../../file", expected: ""},
		{name: absoluteName, expected: ""},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, struct {
			name     string
			expected string
		}{name: `dir\file`, expected: filepath.Join(localRoot, "dir", "file")})
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, storage.localPath(test.name))
		})
	}
}

func TestCachePath(t *testing.T) {
	storage := &TieredStorage{tieredRoot: filepath.Join(string(os.PathSeparator), "root")}

	assert.Equal(
		t,
		filepath.Join(storage.tieredRoot, cacheDirName, "dir", "file"),
		storage.cachePath("dir/file"),
	)
	assert.Empty(t, storage.cachePath("../file"))
}

// restart stops the component and starts a fresh instance on the same root.
func (suite *tieredStorageTestSuite) restart() error {
	suite.Require().NoError(suite.tieredStorage.Stop())
	suite.tieredStorage = NewTieredStorageComponent().(*TieredStorage)
	suite.tieredStorage.SetNextComponent(suite.loopback)
	if err := suite.tieredStorage.Configure(true); err != nil {
		return err
	}
	return suite.tieredStorage.Start(context.Background())
}

func (suite *tieredStorageTestSuite) TestConfigureClearsCacheAndKeepsLocal() {
	defer suite.cleanupTest()

	suite.Require().NoError(os.MkdirAll(filepath.Dir(suite.cacheFile("dir/cached")), 0700))
	suite.Require().NoError(os.WriteFile(suite.cacheFile("dir/cached"), []byte("c"), 0644))
	suite.Require().NoError(os.WriteFile(suite.localFile("owned"), []byte("l"), 0644))

	suite.Require().NoError(suite.restart())

	suite.assert.NoFileExists(suite.cacheFile("dir/cached"))
	suite.assert.DirExists(suite.cacheFile(""))
	suite.assert.FileExists(suite.localFile("owned"))
}

func (suite *tieredStorageTestSuite) TestConfigureRejectsUnexpectedRootEntries() {
	defer suite.cleanupTest()

	stray := filepath.Join(suite.tier_path, "stray")
	suite.Require().NoError(os.WriteFile(stray, []byte("old layout"), 0644))
	suite.Require().NoError(os.WriteFile(suite.cacheFile("cached"), []byte("c"), 0644))

	err := suite.restart()
	suite.Require().Error(err)
	suite.assert.Contains(err.Error(), "stray")
	suite.assert.FileExists(stray)
	// Nothing is changed before the check fails.
	suite.assert.FileExists(suite.cacheFile("cached"))
}

func TestConfigureRejectsMountPathConflict(t *testing.T) {
	root := t.TempDir()
	cached := filepath.Join(root, cacheDirName, "cached")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0700))
	require.NoError(t, os.WriteFile(cached, []byte("cached"), 0600))
	require.NoError(t, config.ReadConfigFromReader(strings.NewReader(fmt.Sprintf(
		"mount-path: %s%c.\ntiered_storage:\n  path: %s\n  max-size-mb: 1\n",
		root, os.PathSeparator, root,
	))))

	storage := NewTieredStorageComponent().(*TieredStorage)
	err := storage.Configure(true)
	require.ErrorContains(t, err, "path is same as mount path")
	assert.FileExists(t, cached)
}

func (suite *tieredStorageTestSuite) TestConfigureIgnoresOSManagedRootEntries() {
	defer suite.cleanupTest()

	const osDataSize = 1 << 20
	osEntries := []string{"System Volume Information", "$Recycle.Bin", "lost+found"}
	for _, name := range osEntries {
		dir := filepath.Join(suite.tier_path, name)
		suite.Require().NoError(os.MkdirAll(dir, 0700))
		suite.Require().
			NoError(os.WriteFile(filepath.Join(dir, "os-data"), make([]byte, osDataSize), 0600))
	}

	suite.Require().NoError(suite.restart())

	for _, name := range osEntries {
		suite.assert.FileExists(filepath.Join(suite.tier_path, name, "os-data"))
	}
	// Only local/ and cache/ count against max-size-mb.
	suite.assert.Less(suite.tieredStorage.diskUsage.Used(), int64(osDataSize))
}

func TestTieredStoragePolicyConfig(t *testing.T) {
	tests := []struct {
		name         string
		config       string
		wantErr      bool
		high         float64
		low          float64
		maxEviction  uint32
		pollInterval time.Duration
		minAge       time.Duration
	}{
		{
			name:   "defaults",
			config: "max-size-mb: 1",
			high:   0.9, low: 0.8, maxEviction: 5000,
			pollInterval: time.Second, minAge: 120 * time.Second,
		},
		{
			name:   "custom",
			config: "max-size-mb: 2\n  high-threshold: 90\n  low-threshold: 70\n  min-age-sec: 30",
			high:   0.9, low: 0.7, maxEviction: 5000,
			pollInterval: time.Second, minAge: 30 * time.Second,
		},
		{
			name:   "zero min age",
			config: "max-size-mb: 1\n  min-age-sec: 0",
			high:   0.9, low: 0.8, maxEviction: 5000,
			pollInterval: time.Second, minAge: 0,
		},
		{
			name:   "default capacity",
			config: "",
			high:   0.9, low: 0.8, maxEviction: 5000,
			pollInterval: time.Second, minAge: 120 * time.Second,
		},
		{name: "negative capacity", config: "max-size-mb: -1", wantErr: true},
		{name: "negative min age", config: "max-size-mb: 1\n  min-age-sec: -1", wantErr: true},
		{
			name:    "reversed thresholds",
			config:  "max-size-mb: 1\n  high-threshold: 60\n  low-threshold: 80",
			wantErr: true,
		},
		{
			name:    "high threshold over 100",
			config:  "max-size-mb: 1\n  high-threshold: 101",
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configuration := fmt.Sprintf(
				"tiered_storage:\n  path: %s\n  %s",
				t.TempDir(),
				test.config,
			)
			require.NoError(t, config.ReadConfigFromReader(strings.NewReader(configuration)))

			storage := NewTieredStorageComponent().(*TieredStorage)
			err := storage.Configure(true)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.InEpsilon(t, test.high, storage.policy.threshold, 0.0001)
			assert.InEpsilon(t, test.low, storage.policy.targetRatio, 0.0001)
			assert.Equal(t, test.maxEviction, storage.policy.maxEviction)
			assert.Equal(t, numUploadWorkers, storage.policy.numWorkers)
			assert.Equal(t, test.pollInterval, storage.policy.pollInterval)
			assert.Equal(t, test.minAge, storage.policy.minAge)
		})
	}
}

func TestTieredStorageDefaultMaxSize(t *testing.T) {
	root := t.TempDir()
	const fileSize = 1 << 20
	for _, tree := range []string{localDirName, cacheDirName} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, tree), 0700))
		require.NoError(
			t,
			os.WriteFile(filepath.Join(root, tree, "file"), make([]byte, fileSize), 0600),
		)
	}
	require.NoError(t, config.ReadConfigFromReader(strings.NewReader(
		fmt.Sprintf("tiered_storage:\n  path: %s\n", root),
	)))

	storage := NewTieredStorageComponent().(*TieredStorage)
	require.NoError(t, storage.Configure(true))

	assert.NoFileExists(t, filepath.Join(root, cacheDirName, "file"))
	used := storage.diskUsage.Used()
	assert.GreaterOrEqual(t, used, int64(fileSize))
	assert.Less(t, used, int64(2*fileSize))
	free, _, err := common.GetAvailFree(root)
	require.NoError(t, err)
	assert.InEpsilon(t, defaultMaxSizeRatio*float64(free+uint64(used)), storage.maxSize, 0.01)
}

func (suite *tieredStorageTestSuite) TestGetAttrLocalOnly() {
	defer suite.cleanupTest()

	const path = "local-only"
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: path, Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("local data")},
	)
	suite.Require().NoError(err)

	attrs, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: path})
	suite.Require().NoError(err)
	suite.assert.Equal(path, attrs.Path)
	suite.assert.EqualValues(len("local data"), attrs.Size)
}

func (suite *tieredStorageTestSuite) TestGetAttrCloudOnly() {
	defer suite.cleanupTest()

	const path = "cloud-only"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("cloud data")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	attrs, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: path})
	suite.Require().NoError(err)
	suite.assert.EqualValues(len("cloud data"), attrs.Size)
	suite.assert.True(attrs.IsModeDefault())
	suite.assert.NoFileExists(suite.localFile(path))
}

func (suite *tieredStorageTestSuite) TestGetAttrPrefersLocalData() {
	defer suite.cleanupTest()

	const path = "local-and-cloud"
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: path, Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: []byte("local data")},
	)
	suite.Require().NoError(err)

	cloudHandle, err := suite.loopback.CreateFile(
		internal.CreateFileOptions{Name: path, Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: cloudHandle, Data: []byte("cloud")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: cloudHandle}),
	)

	attrs, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: path})
	suite.Require().NoError(err)
	suite.assert.EqualValues(len("local data"), attrs.Size)

	cloudAttrs, err := suite.loopback.GetAttr(internal.GetAttrOptions{Name: path})
	suite.Require().NoError(err)
	suite.assert.EqualValues(len("cloud"), cloudAttrs.Size)
}

// lruOrder lists the LRU from tail (next to evict) to head.
func lruOrder(q *lruQueue) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var names []string
	for node := q.tail; node != nil; node = node.prev {
		names = append(names, node.name)
	}
	return names
}

func (suite *tieredStorageTestSuite) TestStartRecoversLocalFilesByMtime() {
	defer suite.cleanupTest()

	now := time.Now()
	files := map[string]time.Duration{
		"newest":     0,
		"dir/oldest": -2 * time.Hour,
		"middle":     -time.Hour,
	}
	for name, age := range files {
		path := suite.localFile(name)
		suite.Require().NoError(os.MkdirAll(filepath.Dir(path), 0700))
		suite.Require().NoError(os.WriteFile(path, []byte(name), 0644))
		suite.Require().NoError(os.Chtimes(path, now.Add(age), now.Add(age)))
	}

	suite.Require().NoError(suite.restart())

	suite.assert.Equal(
		[]string{"dir/oldest", "middle", "newest"},
		lruOrder(suite.tieredStorage.policy),
	)
}

func TestUploadFailureKeepsLocalFile(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	tieredRoot := t.TempDir()
	localPath := filepath.Join(tieredRoot, localDirName, "file")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0644))

	storage := &TieredStorage{
		tieredRoot: tieredRoot,
		fileLocks:  common.NewLockMap(),
		diskUsage:  newDiskUsageTracker(tieredRoot, 0),
	}
	storage.SetNextComponent(next)
	next.EXPECT().CopyFromFile(gomock.Any()).Return(errors.New("upload failed"))

	err := storage.uploadandCleanFile("file")
	require.Error(t, err)
	assert.FileExists(t, localPath)
}

func TestEvictionUploadsNoModeOrOwner(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	path := "local-metadata"
	tieredRoot := t.TempDir()
	localPath := filepath.Join(tieredRoot, localDirName, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0600))

	storage := &TieredStorage{
		tieredRoot: tieredRoot,
		fileLocks:  common.NewLockMap(),
		diskUsage:  newDiskUsageTracker(tieredRoot, 0),
	}
	storage.SetNextComponent(next)

	// Any Chmod or Chown on next fails the test.
	next.EXPECT().CopyFromFile(gomock.Any()).Return(nil)
	require.NoError(t, storage.uploadandCleanFile(path))
	assert.NoFileExists(t, localPath)
}

func TestGetAttrLocalMakesNoCloudCall(t *testing.T) {
	ctrl := gomock.NewController(t)
	// Any call on next fails the test.
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localPath := filepath.Join(root, localDirName, "file")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0644))

	storage := &TieredStorage{tieredRoot: root}
	storage.SetNextComponent(next)

	attrs, err := storage.GetAttr(internal.GetAttrOptions{Name: "file"})
	require.NoError(t, err)
	assert.EqualValues(t, 4, attrs.Size)
	assert.True(t, attrs.IsModeDefault())
}

func TestGetAttrCloudUsesDefaultMode(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	cloudAttr := &internal.ObjAttr{Name: "file", Path: "file"}
	next.EXPECT().GetAttr(internal.GetAttrOptions{Name: "file"}).Return(cloudAttr, nil)
	storage := &TieredStorage{}
	storage.SetNextComponent(next)

	attr, err := storage.GetAttr(internal.GetAttrOptions{Name: "file"})
	require.NoError(t, err)
	assert.True(t, attr.IsModeDefault())
}

func TestCheckCloudReachable(t *testing.T) {
	tests := []struct {
		name      string
		connected bool
		getAttr   error // nil means the object exists
		wantErr   bool
	}{
		{name: "connected", connected: true},
		{name: "offline, not in cloud", getAttr: syscall.ENOENT},
		{name: "offline, in cloud", wantErr: true},
		{
			name:    "offline, unknown",
			getAttr: common.NewNoCachedDataError(&common.CloudUnreachableError{}),
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			next := internal.NewMockComponent(ctrl)
			next.EXPECT().CloudConnected().Return(test.connected)
			next.EXPECT().GetAttr(internal.GetAttrOptions{Name: "file"}).
				Return(&internal.ObjAttr{}, test.getAttr)
			storage := &TieredStorage{}
			storage.SetNextComponent(next)

			_, err := storage.checkCloudReachable("file")
			if !test.wantErr {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, &common.CloudUnreachableError{})
			assert.NotErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func (suite *tieredStorageTestSuite) TestOpenFileExclusiveRejectsExistingCloudObject() {
	defer suite.cleanupTest()

	const path = "existing-cloud"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	_, err = suite.tieredStorage.OpenFile(internal.OpenFileOptions{
		Name: path, Flags: os.O_CREATE | os.O_EXCL | os.O_RDWR, Mode: 0644,
	})
	suite.assert.ErrorIs(err, syscall.EEXIST)
}

func (suite *tieredStorageTestSuite) TestOpenFileExclusiveCreateRejectsExistingCloudObject() {
	defer suite.cleanupTest()

	const path = "exclusive-cloud"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	_, err = suite.tieredStorage.OpenFile(internal.OpenFileOptions{
		Name: path, Flags: os.O_CREATE | os.O_EXCL | os.O_RDWR, Mode: 0644,
	})
	suite.assert.ErrorIs(err, syscall.EEXIST)
}

func (suite *tieredStorageTestSuite) TestOpenFileTruncatesCloudObjectWithoutDownloading() {
	defer suite.cleanupTest()

	const path = "truncate-cloud"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("old cloud data")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	handle, err = suite.tieredStorage.OpenFile(internal.OpenFileOptions{
		Name: path, Flags: os.O_WRONLY | os.O_TRUNC, Mode: 0644,
	})
	suite.Require().NoError(err)
	suite.assert.True(handle.Dirty())
	suite.assert.False(suite.tieredStorage.onCacheCopy(handle))
	info, err := os.Stat(suite.localFile(path))
	suite.Require().NoError(err)
	suite.assert.Zero(info.Size())
	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestOpenFileSharesCacheCopy() {
	defer suite.cleanupTest()

	const path = "shared-cache"
	suite.writeCloudFile(path, "cloud data")

	first, err := suite.openCached(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	// Make a second download detectable.
	suite.writeCloudFile(path, "changed in cloud")

	second, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	suite.assert.True(suite.tieredStorage.onCacheCopy(second))
	buffer := make([]byte, len("cloud data"))
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: second, Data: buffer},
	)
	suite.Require().NoError(err)
	suite.assert.Equal("cloud data", string(buffer))
	suite.assert.EqualValues(2, suite.tieredStorage.fileLocks.Get(path).Count())

	for _, handle := range []*handlemap.Handle{first, second} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
}

func (suite *tieredStorageTestSuite) TestOpenFileHonorsReadOnlyFlag() {
	defer suite.cleanupTest()

	const path = "read-only"
	data := []byte("cloud data")
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	handle, err = suite.tieredStorage.OpenFile(internal.OpenFileOptions{
		Name: path, Flags: os.O_RDONLY,
	})
	suite.Require().NoError(err)
	buffer := make([]byte, len(data))
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Data: buffer},
	)
	suite.Require().NoError(err)
	suite.assert.Equal(data, buffer)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestTruncateOpenLocalFile() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "local-truncate", Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("original")},
	)
	suite.Require().NoError(err)
	used := suite.tieredStorage.diskUsage.Used()

	err = suite.tieredStorage.TruncateFile(internal.TruncateFileOptions{
		Name: "local-truncate", Handle: handle, NewSize: 3,
	})
	suite.Require().NoError(err)
	info, err := handle.GetFileObject().Stat()
	suite.Require().NoError(err)
	suite.assert.EqualValues(3, info.Size())
	suite.assert.True(handle.Dirty())
	suite.assert.Equal(used-int64(len("original")-3), suite.tieredStorage.diskUsage.Used())
}

func (suite *tieredStorageTestSuite) TestTruncateCloudFileByPath() {
	defer suite.cleanupTest()

	const path = "cloud-truncate"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0644})
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("cloud data")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	suite.Require().NoError(suite.tieredStorage.TruncateFile(
		internal.TruncateFileOptions{Name: path, NewSize: 4},
	))
	_, err = suite.loopback.GetAttr(internal.GetAttrOptions{Name: path})
	suite.assert.ErrorIs(err, os.ErrNotExist)
	suite.assert.FileExists(suite.localFile(path))
}

func (suite *tieredStorageTestSuite) TestHandlesNeverSetLibfuseCachedFlag() {
	defer suite.cleanupTest()

	// HandleFlagCached makes libfuse read the file object directly; tiered
	// storage reads go through ReadInBuffer whatever tree the file is in.
	suite.writeCloudFile("cloud", "data")
	cloud, err := suite.openCached(
		internal.OpenFileOptions{Name: "cloud", Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	local, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "local", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.assert.True(suite.tieredStorage.onCacheCopy(cloud))
	suite.assert.False(suite.tieredStorage.onCacheCopy(local))
	for _, handle := range []*handlemap.Handle{cloud, local} {
		suite.assert.False(handle.Cached())
	}

	for _, handle := range []*handlemap.Handle{cloud, local} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
	suite.assert.False(suite.tieredStorage.onCacheCopy(cloud))
}

func (suite *tieredStorageTestSuite) TestWritePromotesCachedFile() {
	defer suite.cleanupTest()

	const path = "dir/promote"
	suite.writeCloudFile(path, "cloud data")
	openRW := internal.OpenFileOptions{Name: path, Flags: os.O_RDWR}
	writer, err := suite.tieredStorage.OpenFile(openRW)
	suite.Require().NoError(err)
	reader, err := suite.tieredStorage.OpenFile(openRW)
	suite.Require().NoError(err)

	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: writer, Data: []byte("LOCAL")},
	)
	suite.Require().NoError(err)

	suite.assert.NoFileExists(suite.cacheFile(path))
	suite.assert.FileExists(suite.localFile(path))
	suite.assert.False(suite.tieredStorage.onCacheCopy(writer))
	suite.assert.Contains(lruOrder(suite.tieredStorage.policy), path)

	// The other handle still works, and sees the promoted file.
	buffer := make([]byte, len("LOCAL data"))
	_, err = suite.tieredStorage.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: reader, Data: buffer},
	)
	suite.Require().NoError(err)
	suite.assert.Equal("LOCAL data", string(buffer))
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: reader, Offset: 5, Data: []byte("!")},
	)
	suite.Require().NoError(err)
	suite.assert.False(suite.tieredStorage.onCacheCopy(reader))

	data, err := os.ReadFile(suite.localFile(path))
	suite.Require().NoError(err)
	suite.assert.Equal("LOCAL!data", string(data))
	for _, handle := range []*handlemap.Handle{writer, reader} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
}

func (suite *tieredStorageTestSuite) TestPromoteNeverOverwritesLocalFile() {
	defer suite.cleanupTest()

	const path = "both-trees"
	suite.writeCloudFile(path, "old cloud")
	handle, err := suite.openCached(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	// Simulate a failed cleanup that left a stray cache/ copy beside local/x.
	suite.Require().NoError(os.WriteFile(suite.localFile(path), []byte("authoritative"), 0644))

	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("X")},
	)
	suite.Require().NoError(err)

	suite.assert.NoFileExists(suite.cacheFile(path))
	data, err := os.ReadFile(suite.localFile(path))
	suite.Require().NoError(err)
	suite.assert.Equal("authoritative", string(data))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
	suite.assert.FileExists(suite.localFile(path))
	suite.assert.Contains(lruOrder(suite.tieredStorage.policy), path)
}

func (suite *tieredStorageTestSuite) TestTruncatePromotesCachedFile() {
	defer suite.cleanupTest()

	const path = "truncate-promote"
	suite.writeCloudFile(path, "cloud data")
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)

	suite.Require().NoError(suite.tieredStorage.TruncateFile(
		internal.TruncateFileOptions{Name: path, Handle: handle, NewSize: 5},
	))

	suite.assert.NoFileExists(suite.cacheFile(path))
	data, err := os.ReadFile(suite.localFile(path))
	suite.Require().NoError(err)
	suite.assert.Equal("cloud", string(data))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestOpenTruncPromotesOpenCachedFile() {
	defer suite.cleanupTest()

	const path = "trunc-open-cached"
	suite.writeCloudFile(path, "cloud data")
	reader, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)

	writer, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_WRONLY | os.O_TRUNC},
	)
	suite.Require().NoError(err)

	suite.assert.False(suite.tieredStorage.onCacheCopy(writer))
	suite.assert.NoFileExists(suite.cacheFile(path))
	info, err := os.Stat(suite.localFile(path))
	suite.Require().NoError(err)
	suite.assert.Zero(info.Size())
	for _, handle := range []*handlemap.Handle{reader, writer} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
}

func (suite *tieredStorageTestSuite) TestOpenFileExclusiveChangesNothing() {
	defer suite.cleanupTest()

	suite.writeCloudFile("cached", "cloud data")
	reader, err := suite.openCached(
		internal.OpenFileOptions{Name: "cached", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	local, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "local", Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: local, Data: []byte("local")},
	)
	suite.Require().NoError(err)
	used := suite.tieredStorage.diskUsage.Used()

	for _, name := range []string{"cached", "local"} {
		_, err = suite.tieredStorage.OpenFile(internal.OpenFileOptions{
			Name: name, Flags: os.O_CREATE | os.O_EXCL | os.O_TRUNC | os.O_RDWR, Mode: 0644,
		})
		suite.assert.ErrorIs(err, syscall.EEXIST)
	}
	suite.assert.FileExists(suite.cacheFile("cached"))
	suite.assert.Equal(used, suite.tieredStorage.diskUsage.Used())
	for _, handle := range []*handlemap.Handle{reader, local} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
}

func (suite *tieredStorageTestSuite) TestRenameFileOverwriteUpdatesUsage() {
	defer suite.cleanupTest()

	for name, data := range map[string]string{"src": "s", "dst": "replaced data"} {
		handle, err := suite.tieredStorage.CreateFile(
			internal.CreateFileOptions{Name: name, Mode: 0644},
		)
		suite.Require().NoError(err)
		_, err = suite.tieredStorage.WriteFile(
			&internal.WriteFileOptions{Handle: handle, Data: []byte(data)},
		)
		suite.Require().NoError(err)
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
	used := suite.tieredStorage.diskUsage.Used()

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}),
	)
	suite.assert.Equal(used-int64(len("replaced data")), suite.tieredStorage.diskUsage.Used())
}

func (suite *tieredStorageTestSuite) TestDownloadToCache() {
	defer suite.cleanupTest()

	suite.writeCloudFile("dir/cloud", "cloud data")
	suite.Require().NoError(suite.tieredStorage.downloadToCache("dir/cloud"))
	data, err := os.ReadFile(suite.cacheFile("dir/cloud"))
	suite.Require().NoError(err)
	suite.assert.Equal("cloud data", string(data))

	err = suite.tieredStorage.downloadToCache("missing")
	suite.assert.Error(err)
	suite.assert.NoFileExists(suite.cacheFile("missing"))
}

func (suite *tieredStorageTestSuite) TestWriteIsNotLimitedByMaxSize() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "big", Mode: 0644},
	)
	suite.Require().NoError(err)
	data := make([]byte, 2*int(suite.tieredStorage.maxSize))
	n, err := suite.tieredStorage.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.Require().NoError(err)
	suite.assert.Equal(len(data), n)
	suite.assert.Greater(
		float64(suite.tieredStorage.diskUsage.Used()),
		suite.tieredStorage.maxSize,
	)

	suite.Require().NoError(suite.tieredStorage.TruncateFile(internal.TruncateFileOptions{
		Name: "big", Handle: handle, NewSize: int64(3 * suite.tieredStorage.maxSize),
	}))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestTruncateInvalidSize() {
	defer suite.cleanupTest()

	err := suite.tieredStorage.TruncateFile(
		internal.TruncateFileOptions{Name: "invalid", NewSize: -1},
	)
	suite.assert.ErrorIs(err, syscall.EINVAL)
}

func (suite *tieredStorageTestSuite) TestSymlink() {
	defer suite.cleanupTest()

	// dangling target
	link := internal.CreateLinkOptions{Name: "dir/link", Target: "../target"}
	suite.Require().NoError(suite.tieredStorage.CreateLink(link))
	suite.assert.ErrorIs(suite.tieredStorage.CreateLink(link), syscall.EEXIST)

	target, err := suite.tieredStorage.ReadLink(internal.ReadLinkOptions{Name: link.Name})
	suite.Require().NoError(err)
	suite.assert.Equal(link.Target, filepath.ToSlash(target))
	attr, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: link.Name})
	suite.Require().NoError(err)
	suite.assert.True(attr.IsSymlink())
	suite.assert.EqualValues(len(link.Target), attr.Size)
	listed := listDir(suite.T(), suite.tieredStorage, "dir")
	suite.Require().Len(listed, 1)
	suite.assert.True(listed[0].IsSymlink())
	suite.assert.EqualValues(len(link.Target), listed[0].Size)

	_, err = suite.loopback.GetAttr(internal.GetAttrOptions{Name: link.Name})
	suite.assert.ErrorIs(err, os.ErrNotExist)
}

func (suite *tieredStorageTestSuite) TestSymlinkIsNeverFollowed() {
	defer suite.cleanupTest()

	outside := filepath.Join(suite.T().TempDir(), "secret")
	suite.Require().NoError(os.WriteFile(outside, []byte("secret"), 0600))
	suite.Require().NoError(suite.tieredStorage.CreateLink(
		internal.CreateLinkOptions{Name: "link", Target: outside},
	))
	policy := suite.tieredStorage.policy

	_, err := suite.tieredStorage.OpenFile(internal.OpenFileOptions{Name: "link"})
	suite.assert.ErrorIs(err, syscall.ELOOP)
	suite.Require().NoError(suite.tieredStorage.FileUsed("link"))
	suite.assert.False(queued(policy, "link"))

	if runtime.GOOS == "windows" {
		// Windows cannot rename over an open destination file.
		suite.Require().NoError(suite.tieredStorage.RenameFile(
			internal.RenameFileOptions{Src: "link", Dst: "file"},
		))
	} else {
		// A link renamed over an open file is not enqueued on release.
		handle, err := suite.tieredStorage.CreateFile(
			internal.CreateFileOptions{Name: "file", Mode: 0644},
		)
		suite.Require().NoError(err)
		suite.Require().NoError(suite.tieredStorage.RenameFile(
			internal.RenameFileOptions{Src: "link", Dst: "file"},
		))
		suite.Require().NoError(suite.tieredStorage.ReleaseFile(
			internal.ReleaseFileOptions{Handle: handle},
		))
		suite.assert.False(queued(policy, "file"))
	}

	// eviction drops a link without uploading it
	policy.Enqueue("file")
	policy.evict("file")
	suite.assert.False(queued(policy, "file"))
	_, err = suite.loopback.GetAttr(internal.GetAttrOptions{Name: "file"})
	suite.assert.ErrorIs(err, os.ErrNotExist)

	suite.Require().NoError(suite.tieredStorage.DeleteFile(
		internal.DeleteFileOptions{Name: "file"},
	))
	suite.assert.NoFileExists(suite.localFile("file"))
	suite.assert.FileExists(outside)
}

func (suite *tieredStorageTestSuite) TestChmodAndChownChangeNothing() {
	defer suite.cleanupTest()

	suite.writeCloudFile("cloud", "cloud")
	suite.Require().NoError(os.WriteFile(suite.localFile("local"), []byte("local"), 0600))
	paths := map[string]string{
		"cloud": filepath.Join(suite.fake_storage_path, "cloud"),
		"local": suite.localFile("local"),
	}
	for name, path := range paths {
		before, err := os.Stat(path)
		suite.Require().NoError(err)
		suite.Require().NoError(suite.tieredStorage.Chmod(
			internal.ChmodOptions{Name: name, Mode: 0444},
		))
		suite.Require().NoError(suite.tieredStorage.Chown(
			internal.ChownOptions{Name: name, Owner: 0, Group: 0},
		))
		after, err := os.Stat(path)
		suite.Require().NoError(err)
		suite.assert.Equal(before.Mode(), after.Mode(), name)
	}
}

func (suite *tieredStorageTestSuite) TestStreamDirMergesLocalAndCloudEntries() {
	defer suite.cleanupTest()

	localHandle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "local", Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: localHandle, Data: []byte("local data")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: localHandle}),
	)

	for _, path := range []string{"cloud", "shared"} {
		handle, err := suite.loopback.CreateFile(
			internal.CreateFileOptions{Name: path, Mode: 0644},
		)
		suite.Require().NoError(err)
		_, err = suite.loopback.WriteFile(
			&internal.WriteFileOptions{Handle: handle, Data: []byte("cloud")},
		)
		suite.Require().NoError(err)
		suite.Require().NoError(
			suite.loopback.ReleaseFile(
				internal.ReleaseFileOptions{Handle: handle},
			),
		)
	}
	sharedHandle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "shared", Flags: os.O_RDWR, Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: sharedHandle, Data: []byte("local data")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: sharedHandle}),
	)

	attrs := listDir(suite.T(), suite.tieredStorage, "")
	suite.Require().Len(attrs, 3)
	suite.assert.ElementsMatch([]string{"cloud", "local", "shared"}, []string{
		attrs[0].Name, attrs[1].Name, attrs[2].Name,
	})
	sizes := map[string]int64{}
	for _, attr := range attrs {
		sizes[attr.Name] = attr.Size
	}
	suite.assert.EqualValues(len("local data"), sizes["local"])
	suite.assert.EqualValues(len("local data"), sizes["shared"])
}

func (suite *tieredStorageTestSuite) TestCreateAndDeleteLocalDirectory() {
	defer suite.cleanupTest()

	const path = "directory"
	suite.Require().NoError(
		suite.tieredStorage.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0755}),
	)
	attrs, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: path})
	suite.Require().NoError(err)
	suite.assert.True(attrs.IsDir())
	suite.assert.True(suite.tieredStorage.IsDirEmpty(internal.IsDirEmptyOptions{Name: path}))
	suite.Require().NoError(suite.tieredStorage.DeleteDir(internal.DeleteDirOptions{Name: path}))
	_, err = suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: path})
	suite.assert.ErrorIs(err, syscall.ENOENT)
}

func (suite *tieredStorageTestSuite) TestSyncDir() {
	defer suite.cleanupTest()

	const path = "directory"
	suite.Require().NoError(
		suite.tieredStorage.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0755}),
	)
	if runtime.GOOS != "windows" {
		suite.Require().NoError(suite.tieredStorage.SyncDir(internal.SyncDirOptions{Name: path}))
	}

	const cloudOnlyPath = "cloud-only"
	suite.Require().NoError(
		suite.loopback.CreateDir(internal.CreateDirOptions{Name: cloudOnlyPath, Mode: 0755}),
	)
	suite.assert.NoDirExists(suite.localFile(cloudOnlyPath))
	suite.Require().NoError(
		suite.tieredStorage.SyncDir(internal.SyncDirOptions{Name: cloudOnlyPath}),
	)
}

func (suite *tieredStorageTestSuite) TestCreateDirUnderCloudOnlyParent() {
	defer suite.cleanupTest()

	suite.Require().
		NoError(suite.loopback.CreateDir(internal.CreateDirOptions{Name: "parent", Mode: 0755}))
	suite.Require().NoError(
		suite.tieredStorage.CreateDir(internal.CreateDirOptions{Name: "parent/child", Mode: 0755}),
	)
	suite.assert.DirExists(suite.localFile("parent/child"))
	// cloud dir is created on eviction
	suite.assert.NoDirExists(filepath.Join(suite.fake_storage_path, "parent", "child"))
}

func (suite *tieredStorageTestSuite) TestLocalEntriesReportDefaultMode() {
	defer suite.cleanupTest()

	suite.writeCloudFile("a/b/cloud", "data")
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "a/b/local", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	suite.Require().NoError(
		suite.tieredStorage.CreateDir(internal.CreateDirOptions{Name: "a/b/dir", Mode: 0777}),
	)

	for _, name := range []string{"a", "a/b", "a/b/local", "a/b/dir"} {
		attr, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: name})
		suite.Require().NoError(err)
		suite.assert.True(attr.IsModeDefault(), name)
	}
	for _, attr := range listDir(suite.T(), suite.tieredStorage, "a/b") {
		if attr.Name != "cloud" {
			suite.assert.True(attr.IsModeDefault(), attr.Name)
		}
	}
	if runtime.GOOS != "windows" {
		for _, dir := range []string{"a", "a/b", "a/b/dir"} {
			info, err := os.Stat(suite.localFile(dir))
			suite.Require().NoError(err)
			suite.assert.Equal(dirPerm, info.Mode().Perm(), dir)
		}
	}
}

func (suite *tieredStorageTestSuite) TestCreateReadOnlyFileIsWritable() {
	defer suite.cleanupTest()

	const path = "read-only"
	handle, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_CREATE | os.O_RDWR, Mode: 0444},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("data")},
	)
	suite.Require().NoError(err)
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
	handle, err = suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	suite.Require().
		NoError(suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

func (suite *tieredStorageTestSuite) TestStreamDirSkipsCacheAndPrefersLocal() {
	defer suite.cleanupTest()

	suite.writeCloudFile("cached", "cloud data")
	suite.writeCloudFile("promoted", "cloud data")
	cached, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "cached", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	promoted, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "promoted", Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(&internal.WriteFileOptions{
		Handle: promoted, Offset: 10, Data: []byte(" and more"),
	})
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: promoted}),
	)

	attrs := listDir(suite.T(), suite.tieredStorage, "")
	sizes := map[string]int64{}
	for _, attr := range attrs {
		sizes[attr.Name] = attr.Size
	}
	suite.assert.EqualValues(len("cloud data"), sizes["cached"])
	suite.assert.EqualValues(len("cloud data and more"), sizes["promoted"])
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: cached}),
	)
}

func TestDeleteDirOfflineChangesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localPath := filepath.Join(root, localDirName, "dir")
	require.NoError(t, os.MkdirAll(localPath, 0700))

	storage := &TieredStorage{tieredRoot: root}
	storage.SetNextComponent(next)
	next.EXPECT().CloudConnected().Return(false)
	next.EXPECT().GetAttr(gomock.Any()).Return(&internal.ObjAttr{}, nil)

	err := storage.DeleteDir(internal.DeleteDirOptions{Name: "dir"})
	assert.ErrorIs(t, err, &common.CloudUnreachableError{})
	assert.DirExists(t, localPath)
}

func (suite *tieredStorageTestSuite) TestStreamDirListsImplicitLocalDirectory() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "directory/file", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
	suite.Require().NoError(
		suite.tieredStorage.OpenDir(internal.OpenDirOptions{Name: "directory"}),
	)

	attrs := listDir(suite.T(), suite.tieredStorage, "directory")
	suite.Require().Len(attrs, 1)
	suite.assert.Equal("directory/file", attrs[0].Path)
	suite.Require().NoError(
		suite.tieredStorage.CloseDir(internal.CloseDirOptions{Name: "directory"}),
	)
}

// listDir pages through StreamDir as libfuse does.
func listDir(t *testing.T, storage *TieredStorage, name string) []*internal.ObjAttr {
	var attrs []*internal.ObjAttr
	token := ""
	for {
		page, nextToken, err := storage.StreamDir(
			internal.StreamDirOptions{Name: name, Token: token},
		)
		require.NoError(t, err)
		// libfuse takes an empty page as the end of the listing.
		require.True(t, len(page) > 0 || nextToken == "", "empty page before the end")
		attrs = append(attrs, page...)
		if nextToken == "" {
			return attrs
		}
		token = nextToken
	}
}

func TestStreamDirListsLocalEntriesOnceAcrossPages(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localDir := filepath.Join(root, localDirName)
	require.NoError(t, os.MkdirAll(localDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "a"), []byte("local"), 0600))

	storage := &TieredStorage{tieredRoot: root}
	storage.SetNextComponent(next)
	// Every name on the second cloud page is local, so that page must be
	// skipped rather than returned empty. attr_cache returns its cached
	// listing, which must not be modified.
	secondPage := []*internal.ObjAttr{{Path: "a", Name: "a"}, {Path: "c", Name: "c"}}
	secondPageCopy := slices.Clone(secondPage)
	next.EXPECT().StreamDir(internal.StreamDirOptions{}).
		Return([]*internal.ObjAttr{{Path: "b", Name: "b"}}, "page2", nil)
	next.EXPECT().StreamDir(internal.StreamDirOptions{Token: "page2"}).
		Return(secondPage, "page3", nil)
	next.EXPECT().StreamDir(internal.StreamDirOptions{Token: "page3"}).
		Return([]*internal.ObjAttr{{Path: "d", Name: "d"}}, "", nil)

	sizes := map[string]int64{}
	var names []string
	for _, attr := range listDir(t, storage, "") {
		names = append(names, attr.Name)
		sizes[attr.Name] = attr.Size
	}
	assert.ElementsMatch(t, []string{"a", "b", "c", "d"}, names)
	assert.EqualValues(t, len("local"), sizes["a"])
	assert.Equal(t, secondPageCopy, secondPage)
}

func TestStreamDirWithoutLocalEntriesStartsWithCloud(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	storage := &TieredStorage{tieredRoot: t.TempDir()}
	storage.SetNextComponent(next)
	cloudAttr := &internal.ObjAttr{Path: "dir/a", Name: "a"}
	next.EXPECT().StreamDir(internal.StreamDirOptions{Name: "dir"}).
		Return([]*internal.ObjAttr{cloudAttr}, "", nil)

	attrs, token, err := storage.StreamDir(internal.StreamDirOptions{Name: "dir"})
	require.NoError(t, err)
	assert.Empty(t, token)
	require.Len(t, attrs, 1)
	assert.Equal(t, "dir/a", attrs[0].Path)
	assert.True(t, attrs[0].IsModeDefault())
}

func (suite *tieredStorageTestSuite) TestRenameLocalOnlyDirectory() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src/file", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)

	suite.Require().NoError(suite.tieredStorage.RenameDir(
		internal.RenameDirOptions{Src: "src", Dst: "dst"},
	))
	suite.assert.NoFileExists(suite.localFile("src/file"))
	suite.assert.FileExists(suite.localFile("dst/file"))
	oldQueued := queued(suite.tieredStorage.policy, "src/file")
	newQueued := queued(suite.tieredStorage.policy, "dst/file")
	suite.assert.False(oldQueued)
	suite.assert.True(newQueued)
}

func (suite *tieredStorageTestSuite) TestRenameMixedDirectory() {
	defer suite.cleanupTest()

	suite.Require().NoError(suite.loopback.CreateDir(
		internal.CreateDirOptions{Name: "src", Mode: 0755},
	))
	cloudHandle, err := suite.loopback.CreateFile(
		internal.CreateFileOptions{Name: "src/cloud", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: cloudHandle}),
	)
	localHandle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src/local", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: localHandle}),
	)

	suite.Require().NoError(suite.tieredStorage.RenameDir(
		internal.RenameDirOptions{Src: "src", Dst: "dst"},
	))
	suite.assert.FileExists(suite.localFile("dst/local"))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, "dst", "cloud"))
	suite.assert.NoDirExists(suite.localFile("src"))
	suite.assert.NoDirExists(filepath.Join(suite.fake_storage_path, "src"))
}

func (suite *tieredStorageTestSuite) TestRenameDirectoryUpdatesOpenHandle() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src/open", Mode: 0644},
	)
	suite.Require().NoError(err)
	handlemap.Add(handle)
	err = suite.tieredStorage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"})
	if runtime.GOOS == "windows" {
		// Windows refuses to rename a directory containing open files.
		suite.Require().ErrorIs(err, os.ErrPermission)
		suite.assert.Equal("src/open", handle.Path)
		suite.assert.FileExists(suite.localFile("src/open"))
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
		return
	}
	suite.Require().NoError(err)
	suite.assert.Equal("dst/open", handle.Path)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
	queued := queued(suite.tieredStorage.policy, "dst/open")
	suite.assert.True(queued)
}

func (suite *tieredStorageTestSuite) TestRenameDirMovesCacheCopiesAndState() {
	defer suite.cleanupTest()
	if runtime.GOOS == "windows" {
		suite.T().Skip("Windows refuses to rename a directory containing open files")
	}

	suite.writeCloudFile("src/cached", "cloud")
	suite.writeCloudFile("src/sub/promoted", "cloud")
	cached, err := suite.openCached(
		internal.OpenFileOptions{Name: "src/cached", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	handlemap.Add(cached)
	promoted, err := suite.tieredStorage.OpenFile(
		internal.OpenFileOptions{Name: "src/sub/promoted", Flags: os.O_RDWR},
	)
	suite.Require().NoError(err)
	handlemap.Add(promoted)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: promoted, Data: []byte("L")},
	)
	suite.Require().NoError(err)

	suite.Require().
		NoError(suite.tieredStorage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"}))

	suite.assert.FileExists(suite.cacheFile("dst/cached"))
	suite.assert.FileExists(suite.localFile("dst/sub/promoted"))
	suite.assert.NoDirExists(suite.cacheFile("src"))
	suite.assert.NoDirExists(suite.localFile("src"))
	suite.assert.Equal("dst/cached", cached.Path)
	suite.assert.Equal("dst/sub/promoted", promoted.Path)
	suite.assert.Equal([]string{"dst/sub/promoted"}, lruOrder(suite.tieredStorage.policy))
	suite.assert.EqualValues(1, suite.tieredStorage.fileLocks.Get("dst/cached").Count())
	suite.assert.EqualValues(0, suite.tieredStorage.fileLocks.Get("src/cached").Count())

	for _, handle := range []*handlemap.Handle{cached, promoted} {
		suite.Require().NoError(
			suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
		)
	}
	suite.assert.NoFileExists(suite.cacheFile("dst/cached"))
}

func (suite *tieredStorageTestSuite) TestRenameDirReplacesEmptyLocalDestination() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src/file", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
	suite.Require().NoError(os.Mkdir(suite.localFile("dst"), 0700))

	err = suite.tieredStorage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"})
	if runtime.GOOS == "windows" {
		suite.Require().ErrorIs(err, os.ErrExist)
		suite.assert.FileExists(suite.localFile("src/file"))
		suite.assert.DirExists(suite.localFile("dst"))
		return
	}
	suite.Require().NoError(err)
	suite.assert.FileExists(suite.localFile("dst/file"))
	suite.assert.NoDirExists(suite.localFile("src"))
}

func TestRenameDirOfflineChangesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	next := internal.NewMockComponent(ctrl)
	root := t.TempDir()
	localPath := filepath.Join(root, localDirName, "src", "file")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0700))
	require.NoError(t, os.WriteFile(localPath, []byte("data"), 0644))

	storage := &TieredStorage{tieredRoot: root, fileLocks: common.NewLockMap()}
	storage.SetNextComponent(next)
	next.EXPECT().CloudConnected().Return(false)
	next.EXPECT().GetAttr(gomock.Any()).Return(&internal.ObjAttr{}, nil)

	err := storage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"})
	assert.ErrorIs(t, err, &common.CloudUnreachableError{})
	assert.FileExists(t, localPath)
	assert.NoDirExists(t, filepath.Join(root, localDirName, "dst"))
}

func (suite *tieredStorageTestSuite) writeCloudFile(name, data string) {
	cloudDir := filepath.Join(suite.fake_storage_path, filepath.Dir(filepath.FromSlash(name)))
	suite.Require().NoError(os.MkdirAll(cloudDir, 0755))
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0644})
	suite.Require().NoError(err)
	_, err = suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte(data)},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))
}

func (suite *tieredStorageTestSuite) TestRenameFileCloudFailureRevertsLocalRename() {
	defer suite.cleanupTest()

	suite.writeCloudFile("src", "data")
	handle, err := suite.openCached(
		internal.OpenFileOptions{Name: "src", Flags: os.O_RDWR, Mode: 0644},
	)
	suite.Require().NoError(err)
	// An existing cloud directory makes the cloud rename fail.
	suite.Require().NoError(os.Mkdir(filepath.Join(suite.fake_storage_path, "dst"), 0755))

	err = suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"})
	suite.Require().Error(err)
	suite.assert.FileExists(suite.cacheFile("src"))
	suite.assert.NoFileExists(suite.cacheFile("dst"))
	suite.assert.Equal("src", handle.Path)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestRenameFileDeletesStateObjects() {
	defer suite.cleanupTest()

	suite.writeCloudFile("src", "data")
	// pull src into cache
	handle, err := suite.openCached(
		internal.OpenFileOptions{Name: "src", Flags: os.O_RDWR, Mode: 0644},
	)
	suite.Require().NoError(err)
	handlemap.Add(handle)
	suite.assert.FileExists(suite.cacheFile("src"))
	// create dst in local (so rename promotes both)
	handleDst, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "dir/dst", Mode: 0644},
	)
	suite.Require().NoError(err)
	handlemap.Add(handleDst)
	err = suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handleDst})
	suite.Require().NoError(err)
	suite.assert.FileExists(suite.localFile("dir/dst"))
	// create stale dst in cloud
	suite.writeCloudFile("dir/dst", "stale")

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dir/dst"}),
	)
	suite.assert.FileExists(suite.localFile("dir/dst"))
	suite.assert.NoFileExists(suite.localFile("src"))
	suite.assert.NoFileExists(suite.cacheFile("src"))
	suite.assert.NoFileExists(suite.cacheFile("dir/dst"))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, "dir", "dst"))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, "src"))
	suite.assert.Equal("dir/dst", handle.Path)
	suite.assert.Equal([]string{"dir/dst"}, lruOrder(suite.tieredStorage.policy))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
}

func (suite *tieredStorageTestSuite) TestRenameOpenCachedFile() {
	defer suite.cleanupTest()

	suite.writeCloudFile("src", "data")
	handle, err := suite.openCached(
		internal.OpenFileOptions{Name: "src", Flags: os.O_RDONLY, Mode: 0644},
	)
	suite.Require().NoError(err)
	handlemap.Add(handle)

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}),
	)
	suite.assert.FileExists(suite.cacheFile("dst"))
	suite.assert.NoFileExists(suite.localFile("dst"))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, "dst"))
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)
	suite.assert.NoFileExists(suite.cacheFile("dst"))
}

func (suite *tieredStorageTestSuite) TestRenameFileNeverUploadedSucceeds() {
	defer suite.cleanupTest()

	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}),
	)
	suite.assert.FileExists(suite.localFile("dst"))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, "dst"))
}

func TestStatFsAddsDiskUsage(t *testing.T) {
	t.Run("reduces free and avail within capacity", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		next := internal.NewMockComponent(ctrl)
		tracker := newDiskUsageTracker(t.TempDir(), time.Hour)
		tracker.Add(100 * 4096)

		storage := &TieredStorage{diskUsage: tracker}
		storage.SetNextComponent(next)
		next.EXPECT().StatFs().Return(&common.Statfs_t{
			Bsize:  4096,
			Blocks: 1000,
			Bfree:  800,
			Bavail: 800,
		}, true, nil)

		stat, populated, err := storage.StatFs()
		require.NoError(t, err)
		assert.True(t, populated)
		assert.Equal(t, uint64(1000), stat.Blocks)
		assert.Equal(t, uint64(700), stat.Bfree)
		assert.Equal(t, uint64(700), stat.Bavail)
	})

	t.Run("grows total blocks when usage exceeds free", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		next := internal.NewMockComponent(ctrl)
		tracker := newDiskUsageTracker(t.TempDir(), time.Hour)
		tracker.Add(100 * 4096)

		storage := &TieredStorage{diskUsage: tracker}
		storage.SetNextComponent(next)
		next.EXPECT().StatFs().Return(&common.Statfs_t{
			Bsize:  4096,
			Blocks: 1000,
			Bfree:  50,
			Bavail: 50,
		}, true, nil)

		stat, populated, err := storage.StatFs()
		require.NoError(t, err)
		assert.True(t, populated)
		assert.Equal(t, uint64(1050), stat.Blocks)
		assert.Equal(t, uint64(0), stat.Bfree)
		assert.Equal(t, uint64(0), stat.Bavail)
	})
}

func TestRenameFileResetsMinAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		next := internal.NewMockComponent(ctrl)
		next.EXPECT().CloudConnected().AnyTimes().Return(true)
		next.EXPECT().GetAttr(gomock.Any()).AnyTimes().Return(nil, os.ErrNotExist)
		next.EXPECT().DeleteFile(gomock.Any()).AnyTimes().Return(os.ErrNotExist)

		root := t.TempDir()
		require.NoError(t, makeTieredRoot(root))
		fileLocks := common.NewLockMap()
		storage := &TieredStorage{
			tieredRoot: root,
			fileLocks:  fileLocks,
			diskUsage:  newDiskUsageTracker(root, time.Hour),
			policy: newLRUQueue(lruQueueConfig{
				localRoot: filepath.Join(root, localDirName),
				fileLocks: fileLocks,
				minAge:    2 * time.Minute,
			}),
		}
		storage.SetNextComponent(next)

		for _, name := range []string{"src", "other"} {
			h, err := storage.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0644})
			require.NoError(t, err)
			_, err = storage.WriteFile(&internal.WriteFileOptions{Handle: h, Data: []byte("data")})
			require.NoError(t, err)
			require.NoError(t, storage.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		}

		time.Sleep(3 * time.Minute)
		require.NoError(t, storage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}))

		// dst was just renamed so only "other" is eligible; once minAge passes, dst is eligible too.
		assert.Equal(t, []string{"other"}, storage.policy.nominate(100, 10))
		time.Sleep(2 * time.Minute)
		assert.Equal(t, []string{"other", "dst"}, storage.policy.nominate(100, 10))
	})
}

func (suite *tieredStorageTestSuite) TestRenameFileLocalReplacesCloudDst() {
	defer suite.cleanupTest()

	// dst is cloud-only; src is local-only and has never been uploaded.
	suite.writeCloudFile("dst", "old cloud dst")
	handle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src", Mode: 0644},
	)
	suite.Require().NoError(err)
	_, err = suite.tieredStorage.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("local src")},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}),
	)

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}),
	)
	// The replaced cloud object must not linger behind local/dst.
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, "dst"))
	data, err := os.ReadFile(suite.localFile("dst"))
	suite.Require().NoError(err)
	suite.assert.Equal("local src", string(data))
}

func (suite *tieredStorageTestSuite) TestRenameFileReplacesCopyInOtherTree() {
	defer suite.cleanupTest()

	// dst is local-owned; src is a cloud file that is open in cache/.
	suite.writeCloudFile("src", "cloud src")
	dstHandle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "dst", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: dstHandle}),
	)
	srcHandle, err := suite.openCached(
		internal.OpenFileOptions{Name: "src", Flags: os.O_RDONLY},
	)
	suite.Require().NoError(err)
	handlemap.Add(srcHandle)

	suite.Require().NoError(
		suite.tieredStorage.RenameFile(internal.RenameFileOptions{Src: "src", Dst: "dst"}),
	)
	// The cached copy replaced local/dst in place, so dst is in one tree.
	suite.assert.NoFileExists(suite.cacheFile("dst"))
	data, err := os.ReadFile(suite.localFile("dst"))
	suite.Require().NoError(err)
	suite.assert.Equal("cloud src", string(data))
	attrs, err := suite.tieredStorage.GetAttr(internal.GetAttrOptions{Name: "dst"})
	suite.Require().NoError(err)
	suite.assert.EqualValues(len("cloud src"), attrs.Size)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: srcHandle}),
	)
}

func (suite *tieredStorageTestSuite) TestRenameDirCloudFailureRevertsLocalRename() {
	defer suite.cleanupTest()
	if runtime.GOOS == "windows" {
		suite.T().Skip("Windows refuses to rename a directory containing open files")
	}

	suite.Require().NoError(suite.loopback.CreateDir(
		internal.CreateDirOptions{Name: "src", Mode: 0755},
	))
	suite.writeCloudFile("src/cloud", "data")
	cloudHandle, err := suite.openCached(
		internal.OpenFileOptions{Name: "src/cloud", Flags: os.O_RDONLY, Mode: 0644},
	)
	suite.Require().NoError(err)
	handlemap.Add(cloudHandle)
	localHandle, err := suite.tieredStorage.CreateFile(
		internal.CreateFileOptions{Name: "src/local", Mode: 0644},
	)
	suite.Require().NoError(err)
	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: localHandle}),
	)
	// A non-empty cloud directory makes the cloud rename fail.
	suite.Require().NoError(os.Mkdir(filepath.Join(suite.fake_storage_path, "dst"), 0755))
	suite.Require().NoError(os.WriteFile(
		filepath.Join(suite.fake_storage_path, "dst", "existing"),
		[]byte("existing"),
		0644,
	))

	err = suite.tieredStorage.RenameDir(internal.RenameDirOptions{Src: "src", Dst: "dst"})
	suite.Require().Error(err)
	suite.assert.DirExists(suite.localFile("src"))
	suite.assert.NoDirExists(suite.localFile("dst"))
	suite.assert.NoFileExists(suite.localFile("dst/local"))
	suite.assert.FileExists(suite.localFile("src/local"))
	suite.assert.Equal("src/cloud", cloudHandle.Path)
	suite.assert.FileExists(suite.cacheFile("src/cloud"))
	suite.assert.NoDirExists(suite.cacheFile("dst"))
	suite.assert.Equal([]string{"src/local"}, lruOrder(suite.tieredStorage.policy))

	suite.Require().NoError(
		suite.tieredStorage.ReleaseFile(internal.ReleaseFileOptions{Handle: cloudHandle}),
	)
	data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, "src", "cloud"))
	suite.Require().NoError(err)
	suite.assert.Equal("data", string(data))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, "dst", "cloud"))
}

func TestTieredStorageTestSuite(t *testing.T) {
	suite.Run(t, new(tieredStorageTestSuite))
}
