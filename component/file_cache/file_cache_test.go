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

package file_cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/component/loopback"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/handlemap"
	"go.uber.org/mock/gomock"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

var home_dir, _ = os.UserHomeDir()

type fileCacheTestSuite struct {
	suite.Suite
	assert            *assert.Assertions
	fileCache         *FileCache
	loopback          internal.Component
	cache_path        string // uses os.Separator (filepath.Join)
	fake_storage_path string // uses os.Separator (filepath.Join)
	configString      string
	useMock           bool
	mockCtrl          *gomock.Controller
	mock              *internal.MockComponent
}

func newLoopbackFS() internal.Component {
	loopback := loopback.NewLoopbackFSComponent()
	_ = loopback.Configure(true)

	return loopback
}

func newTestFileCache(next internal.Component) *FileCache {

	fileCache := NewFileCacheComponent()
	fileCache.SetNextComponent(next)
	err := fileCache.Configure(true)
	if err != nil {
		panic(fmt.Sprintf("Unable to configure file cache: %v", err))
	}

	return fileCache.(*FileCache)
}

func randomString(length int) string {
	b := make([]byte, length)
	_, err := rand.Read(b)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)[:length]
}

func (suite *fileCacheTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic(fmt.Sprintf("Unable to set silent logger as default: %v", err))
	}
	rand := randomString(8)
	suite.cache_path = filepath.Join(home_dir, "file_cache"+rand)
	suite.fake_storage_path = filepath.Join(home_dir, "fake_storage"+rand)
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.useMock = false
	log.Debug("%s", defaultConfig)

	// Delete the temp directories created
	err = os.RemoveAll(suite.cache_path)
	if err != nil {
		fmt.Printf(
			"fileCacheTestSuite::SetupTest : os.RemoveAll(%s) failed [%v]\n",
			suite.cache_path,
			err,
		)
	}
	err = os.RemoveAll(suite.fake_storage_path)
	if err != nil {
		fmt.Printf(
			"fileCacheTestSuite::SetupTest : os.RemoveAll(%s) failed [%v]\n",
			suite.fake_storage_path,
			err,
		)
	}
	suite.setupTestHelper(defaultConfig)
}

func (suite *fileCacheTestSuite) setupTestHelper(configuration string) {
	suite.assert = assert.New(suite.T())
	suite.configString = configuration

	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	if suite.useMock {
		suite.mockCtrl = gomock.NewController(suite.T())
		suite.mock = internal.NewMockComponent(suite.mockCtrl)
		suite.fileCache = newTestFileCache(suite.mock)
		// always simulate being offline
		suite.mock.EXPECT().CloudConnected().AnyTimes().Return(false)
	} else {
		suite.loopback = newLoopbackFS()
		suite.fileCache = newTestFileCache(suite.loopback)
		err = suite.loopback.Start(context.Background())
		suite.assert.NoError(err)
	}
	err = suite.fileCache.Start(context.Background())
	if err != nil {
		panic(fmt.Sprintf("Unable to start file cache [%s]", err.Error()))
	}

}

// setupMockWithConnection : mock-backed file cache whose cloud connection the test controls
func (suite *fileCacheTestSuite) setupMockWithConnection(configuration string) *atomic.Bool {
	suite.assert = assert.New(suite.T())
	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	suite.mockCtrl = gomock.NewController(suite.T())
	suite.mock = internal.NewMockComponent(suite.mockCtrl)
	suite.fileCache = newTestFileCache(suite.mock)
	suite.useMock = true
	connected := &atomic.Bool{}
	connected.Store(true)
	suite.mock.EXPECT().CloudConnected().AnyTimes().DoAndReturn(connected.Load)
	suite.assert.NoError(suite.fileCache.Start(context.Background()))
	return connected
}

func (suite *fileCacheTestSuite) cleanupTest() {
	err := suite.fileCache.Stop()
	if err != nil {
		panic(fmt.Sprintf("Unable to stop file cache [%s]", err.Error()))
	}
	if suite.useMock {
		suite.mockCtrl.Finish()
	} else {
		err = suite.loopback.Stop()
		suite.assert.NoError(err)
	}

	// Delete the temp directories created
	err = os.RemoveAll(suite.cache_path)
	suite.assert.NoError(err)
	err = os.RemoveAll(suite.fake_storage_path)
	suite.assert.NoError(err)
}

// Tests the default configuration of file cache
func (suite *fileCacheTestSuite) TestEmpty() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	emptyConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		emptyConfig,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal("lru", suite.fileCache.policy.Name())

	suite.assert.EqualValues(defaultMaxEviction, suite.fileCache.policy.(*lruPolicy).maxEviction)
	suite.assert.Equal(defaultMaxThreshold, int(suite.fileCache.policy.(*lruPolicy).highThreshold))
	suite.assert.Equal(defaultMinThreshold, int(suite.fileCache.policy.(*lruPolicy).lowThreshold))

	suite.assert.False(suite.fileCache.createEmptyFile)
	suite.assert.False(suite.fileCache.allowNonEmpty)
	suite.assert.InDelta(216000, suite.fileCache.cacheTimeout, 1.0)
}

// Tests configuration of file cache
func (suite *fileCacheTestSuite) TestConfig() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 60
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path,
		policy,
		maxSizeMb,
		cacheTimeout,
		maxDeletion,
		highThreshold,
		lowThreshold,
		createEmptyFile,
		allowNonEmptyTemp,
		cleanupOnStart,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.EqualValues(suite.fileCache.policy.(*lruPolicy).maxEviction, maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func (suite *fileCacheTestSuite) TestNegativeCacheSize() {
	defer suite.cleanupTest()
	var cacheSize float64 = -100

	configStr := fmt.Sprintf(
		"file_cache:\n  path: %s\n  max-size-mb: %f\n",
		suite.cache_path,
		cacheSize,
	)

	err := config.ReadConfigFromReader(strings.NewReader(configStr))
	suite.assert.NoError(err)

	fc := NewFileCacheComponent()
	err = fc.Configure(true)
	suite.assert.Error(err)
	suite.assert.Contains(
		err.Error(),
		fmt.Sprintf("max-size-mb: %f must be greater than 0", cacheSize),
	)
}

func (suite *fileCacheTestSuite) TestDefaultCacheSize() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Setup
	config := fmt.Sprintf("file_cache:\n  path: %s\n", suite.cache_path)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)
	var freeDisk int
	if runtime.GOOS == "windows" {
		cmd := exec.Command("fsutil", "volume", "diskfree", suite.cache_path)
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		suite.assert.NoError(err)

		output := out.String()
		re := regexp.MustCompile(`Total free bytes\s+:\s+([\d,]+)`)
		matches := re.FindStringSubmatch(output)
		suite.assert.GreaterOrEqual(len(matches), 2)
		totalFreeBytesStr := strings.ReplaceAll(matches[1], ",", "")
		freeDisk, err = strconv.Atoi(totalFreeBytesStr)
		suite.assert.NoError(err)
	} else {
		cmd := exec.Command(
			"bash",
			"-c",
			fmt.Sprintf("df -B1 %s | awk 'NR==2{print $4}'", suite.cache_path),
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		suite.assert.NoError(err)
		freeDisk, err = strconv.Atoi(strings.TrimSpace(out.String()))
		suite.assert.NoError(err)
	}
	expected := uint64(0.8 * float64(freeDisk))
	actual := suite.fileCache.maxCacheSizeMB * MB
	difference := math.Abs(float64(actual) - float64(expected))
	tolerance := 0.10 * float64(math.Max(float64(actual), float64(expected)))
	suite.assert.LessOrEqual(difference, tolerance, "mssg:", actual, expected)
}

func (suite *fileCacheTestSuite) TestConfigPolicyTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 60
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path,
		policy,
		maxSizeMb,
		cacheTimeout,
		maxDeletion,
		highThreshold,
		lowThreshold,
		createEmptyFile,
		allowNonEmptyTemp,
		cleanupOnStart,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).cacheTimeout), cacheTimeout)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func (suite *fileCacheTestSuite) TestConfigPolicyDefaultTimeout() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := defaultFileCacheTimeout
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path,
		policy,
		maxSizeMb,
		maxDeletion,
		highThreshold,
		lowThreshold,
		createEmptyFile,
		allowNonEmptyTemp,
		cleanupOnStart,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).cacheTimeout), cacheTimeout)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(int(suite.fileCache.cacheTimeout), cacheTimeout)
}

func (suite *fileCacheTestSuite) TestConfigZero() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	policy := "lru"
	maxSizeMb := 1024
	cacheTimeout := 0
	maxDeletion := 10
	highThreshold := 90
	lowThreshold := 10
	createEmptyFile := true
	allowNonEmptyTemp := true
	cleanupOnStart := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  policy: %s\n  max-size-mb: %d\n  timeout-sec: %d\n  max-eviction: %d\n  high-threshold: %d\n  low-threshold: %d\n  create-empty-file: %t\n  allow-non-empty-temp: %t\n  cleanup-on-start: %t",
		suite.cache_path,
		policy,
		maxSizeMb,
		cacheTimeout,
		maxDeletion,
		highThreshold,
		lowThreshold,
		createEmptyFile,
		allowNonEmptyTemp,
		cleanupOnStart,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	suite.assert.Equal(suite.fileCache.tmpPath, suite.cache_path)
	suite.assert.Equal(suite.fileCache.policy.Name(), policy)

	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxSizeMB), maxSizeMb)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).maxEviction), maxDeletion)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).highThreshold), highThreshold)
	suite.assert.Equal(int(suite.fileCache.policy.(*lruPolicy).lowThreshold), lowThreshold)

	suite.assert.Equal(suite.fileCache.createEmptyFile, createEmptyFile)
	suite.assert.Equal(suite.fileCache.allowNonEmpty, allowNonEmptyTemp)
	suite.assert.Equal(minimumFileCacheTimeout, int(suite.fileCache.cacheTimeout))
}

func (suite *fileCacheTestSuite) TestDefaultFilePath() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	config := "file_cache:\n  offload-io: true"
	suite.setupTestHelper(
		config,
	)

	suite.assert.Equal("file_cache", suite.fileCache.Name())
	homeDir, err := os.UserHomeDir()
	suite.assert.NoError(err)
	suite.assert.Equal(filepath.Join(homeDir, ".cloudfuse", "file_cache"), suite.fileCache.tmpPath)
}

// Tests CreateDir
func (suite *fileCacheTestSuite) TestCreateDir() {
	defer suite.cleanupTest()
	path := "a"
	options := internal.CreateDirOptions{Name: path}
	err := suite.fileCache.CreateDir(options)
	suite.assert.NoError(err)

	// Path should be added to the file cache
	suite.assert.DirExists(filepath.Join(suite.cache_path, path))
	// Path should be in fake storage
	suite.assert.DirExists(filepath.Join(suite.fake_storage_path, path))
}

// Tests CreateDir
func (suite *fileCacheTestSuite) TestCreateDirErrExist() {
	defer suite.cleanupTest()
	path := "a"
	options := internal.CreateDirOptions{Name: path}
	err := suite.fileCache.CreateDir(options)
	suite.assert.NoError(err)
	// test
	err = suite.fileCache.CreateDir(options)
	suite.assert.ErrorIs(err, os.ErrExist)
}

// Tests CreateDir
func (suite *fileCacheTestSuite) TestCreateDirOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()
	// setup
	path := "a"
	options := internal.CreateDirOptions{Name: path}
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: path}).Return(nil, os.ErrNotExist)
	err := suite.fileCache.CreateDir(options)
	suite.assert.NoError(err)

	// Path should be added to the file cache
	suite.assert.DirExists(filepath.Join(suite.cache_path, path))
}

func (suite *fileCacheTestSuite) TestStreamDirShowsOfflineCreatedDirectory() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dirName := "offline-created-dir"
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: dirName}).
		Return(nil, os.ErrNotExist)

	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dirName, Mode: 0777})
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: "", Token: ""}).
		Return([]*internal.ObjAttr{}, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: dirName}).
		Return(nil, &common.CloudUnreachableError{})

	attrs, token, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: ""})
	suite.assert.NoError(err)
	suite.assert.Empty(token)

	foundDir := false
	for _, attr := range attrs {
		if attr != nil && attr.Name == dirName && attr.IsDir() {
			foundDir = true
			break
		}
	}
	suite.assert.True(foundDir, "offline-created directory should appear in StreamDir output")
}

func (suite *fileCacheTestSuite) TestCreateFileInsideOfflineCreatedDirectory() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dirName := "offline-parent"
	filePath := dirName + "/nested.txt"

	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: dirName}).
		Return(nil, os.ErrNotExist)
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dirName, Mode: 0777})
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: filePath}).
		Return(nil, os.ErrNotExist)
	h, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: filePath, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	suite.assert.FileExists(filepath.Join(suite.cache_path, filePath))

	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: dirName, Token: ""}).
		Return([]*internal.ObjAttr{}, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: filePath}).
		Return(nil, &common.CloudUnreachableError{})

	attrs, token, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: dirName})
	suite.assert.NoError(err)
	suite.assert.Empty(token)

	foundFile := false
	for _, attr := range attrs {
		if attr != nil && attr.Path == filePath {
			foundFile = true
			break
		}
	}
	suite.assert.True(
		foundFile,
		"file in offline-created directory should appear in StreamDir output",
	)
}

func (suite *fileCacheTestSuite) TestDeleteDir() {
	defer suite.cleanupTest()
	// Setup

	dir := "dir"
	path := dir + "/file"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0777})
	suite.assert.NoError(err)
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	// The file (and directory) is in the cache and storage (see TestCreateFileInDirCreateEmptyFile)
	// Delete the file since we can only delete empty directories
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Delete the directory
	err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: dir})
	suite.assert.NoError(err)
	// Directory should not be cached
	suite.assert.NoDirExists(filepath.Join(suite.cache_path, dir))
}

func (suite *fileCacheTestSuite) TestDeleteDirOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-delete-dir"
	err := os.MkdirAll(filepath.Join(suite.cache_path, dir), 0777)
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		DeleteDir(internal.DeleteDirOptions{Name: dir}).
		Return(&common.CloudUnreachableError{})

	err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: dir})
	suite.assert.NoError(err)
	suite.assert.NoDirExists(filepath.Join(suite.cache_path, dir))

	op, exists := suite.fileCache.pendingOps.Load(dir)
	suite.assert.True(exists, "directory delete should be queued in pendingOps")
	if exists {
		suite.assert.Equal(pendingFlags{isDir: true, isDeletion: true}, op)
	}
}

func (suite *fileCacheTestSuite) TestOfflineCreateThenDeleteDirKeepsPendingKeyAsProvided() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-create-delete-dir"
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: dir}).
		Return(nil, os.ErrNotExist)
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0777})
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		DeleteDir(internal.DeleteDirOptions{Name: dir}).
		Return(&common.CloudUnreachableError{})
	err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: dir})
	suite.assert.NoError(err)

	op, found := suite.fileCache.pendingOps.Load(dir)
	suite.assert.True(found, "directory key should be present as provided")
	if found {
		suite.assert.Equal(pendingFlags{isDir: true, isDeletion: true}, op)
	}
}

func (suite *fileCacheTestSuite) TestStreamDirError() {
	defer suite.cleanupTest()
	// Setup
	name := "dir" // Does not exist in cache or storage

	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.Error(err)
	suite.assert.Empty(dir)
}

func (suite *fileCacheTestSuite) TestStreamDirOfflineCachedData() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "offline-stream"
	attrs := []*internal.ObjAttr{
		{Path: name + "/file1", Name: "file1"},
	}

	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: name, Token: ""}).
		Return(attrs, "", &common.CloudUnreachableError{})

	dir, token, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.Empty(token)
	suite.assert.Len(dir, 1)
	suite.assert.Equal(name+"/file1", dir[0].Path)
}

func (suite *fileCacheTestSuite) TestStreamDirOfflineNoCachedData() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "offline-stream-no-cache"
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: name, Token: ""}).
		Return(
			nil,
			"",
			&common.NoCachedDataError{
				Message:    "no cached metadata",
				CacheError: &common.CloudUnreachableError{},
			},
		)

	dir, token, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.Error(err)
	suite.assert.Empty(token)
	suite.assert.Empty(dir)
}

func (suite *fileCacheTestSuite) TestStreamDirCase1() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := name + "/subdir"
	file1 := name + "/file1"
	file2 := name + "/file2"
	file3 := name + "/file3"
	// Create files directly in "fake_storage"
	err := suite.loopback.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: file1})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	handle, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file2})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	handle, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.Equal(subdir, dir[3].Path)
}

func (suite *fileCacheTestSuite) TestStreamDirCase2() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := name + "/subdir"
	file1 := name + "/file1"
	file2 := name + "/file2"
	file3 := name + "/file3"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.Equal(subdir, dir[3].Path)
}

func (suite *fileCacheTestSuite) TestStreamDirCase3() {
	defer suite.cleanupTest()
	suite.fileCache.createEmptyFile = true
	// Setup
	name := "dir"
	subdir := name + "/subdir"
	file1 := name + "/file1"
	file2 := name + "/file2"
	file3 := name + "/file3"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)
	// Truncate causes these files to be written to fake storage
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file1, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file2, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file3, NewSize: 1024})
	suite.assert.NoError(err)
	// Change the sizes directly in fake storage
	err = suite.loopback.TruncateFile(
		internal.TruncateFileOptions{Name: file1},
	) // Length is default 0
	suite.assert.NoError(err)
	err = suite.loopback.TruncateFile(internal.TruncateFileOptions{Name: file2})
	suite.assert.NoError(err)
	err = suite.loopback.TruncateFile(internal.TruncateFileOptions{Name: file3})
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)
	suite.assert.Len(dir, 4)
	suite.assert.Equal(file1, dir[0].Path)
	suite.assert.EqualValues(1024, dir[0].Size)
	suite.assert.Equal(file2, dir[1].Path)
	suite.assert.EqualValues(1024, dir[1].Size)
	suite.assert.Equal(file3, dir[2].Path)
	suite.assert.EqualValues(1024, dir[2].Size)
	suite.assert.Equal(subdir, dir[3].Path)
	suite.fileCache.createEmptyFile = false
}

func pos(s []*internal.ObjAttr, e string) int {
	for i, v := range s {
		if v.Path == e {
			return i
		}
	}
	return -1
}

func (suite *fileCacheTestSuite) TestStreamDirMixed() {
	defer suite.cleanupTest()
	// Setup
	name := "dir"
	subdir := name + "/subdir"
	file1 := name + "/file1" // case 1
	file2 := name + "/file2" // case 2
	file3 := name + "/file3" // case 3
	file4 := name + "/file4" // case 4

	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)

	// By default createEmptyFile is false, so we will not create these files in storage until they are closed.
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file2, NewSize: 1024})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file3, NewSize: 1024})
	suite.assert.NoError(err)

	// Create the files in fake_storage and simulate different sizes
	handle, err := suite.loopback.CreateFile(
		internal.CreateFileOptions{Name: file1, Mode: 0777},
	) // Length is default 0
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	handle, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file3, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, err = suite.loopback.CreateFile(internal.CreateFileOptions{Name: file4, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file4, NewSize: 1024})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file4, NewSize: 0})
	suite.assert.NoError(err)

	// Read the Directory
	dir, _, err := suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
	suite.assert.NoError(err)
	suite.assert.NotEmpty(dir)

	var i int
	i = pos(dir, file1)
	suite.assert.EqualValues(0, dir[i].Size)

	i = pos(dir, file3)
	suite.assert.EqualValues(1024, dir[i].Size)

	i = pos(dir, file2)
	suite.assert.EqualValues(1024, dir[i].Size)

	i = pos(dir, file4)
	suite.assert.EqualValues(0, dir[i].Size)
}

func (suite *fileCacheTestSuite) TestFileUsed() {
	defer suite.cleanupTest()
	err := suite.fileCache.FileUsed("temp")
	suite.assert.NoError(err)
	suite.assert.True(suite.fileCache.policy.IsCached(filepath.Join(suite.cache_path, "temp")))
}

// File cache does not have CreateDir Method implemented hence results are undefined here
func (suite *fileCacheTestSuite) TestIsDirEmpty() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.True(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyWithCachePathInName() {
	defer suite.cleanupTest()

	// object names always use '/' and have no volume name (needed on Windows)
	cachePathName := filepath.ToSlash(
		strings.TrimPrefix(suite.cache_path, filepath.VolumeName(suite.cache_path)),
	)
	name := "prefix" + cachePathName + "/empty"
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.cache_path, name, "child"), 0755))
	suite.Require().NoError(os.MkdirAll(filepath.Join(suite.fake_storage_path, name), 0755))

	suite.assert.True(suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: name}))
	_, err := os.Stat(filepath.Join(suite.cache_path, name))
	suite.assert.True(os.IsNotExist(err))
}

func (suite *fileCacheTestSuite) TestIsDirEmptyFalse() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	subdir := path + "/subdir"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: subdir, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyFalseInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "dir"
	file := path + "/file"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyOfflineEmptyDir() {
	// Offline: attribute cache has no entries and GetAttr confirms listing is complete -> empty
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-empty-dir"
	suite.mock.EXPECT().
		IsDirEmpty(internal.IsDirEmptyOptions{Name: dir}).
		Return(false)
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: dir, Count: 1}).
		Return(nil, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().
		GetAttr(gomock.Any()).
		Return(nil, common.NewCloudUnreachableError(os.ErrNotExist))

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: dir})
	suite.assert.True(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyOfflineEmptyDirListingIncomplete() {
	// Offline: attribute cache has no entries and GetAttr confirms listing is complete -> empty
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-empty-dir"
	suite.mock.EXPECT().
		IsDirEmpty(internal.IsDirEmptyOptions{Name: dir}).
		Return(false)
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: dir, Count: 1}).
		Return(nil, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().GetAttr(gomock.Any()).
		Return(nil, common.NewNoCachedDataError(common.NewCloudUnreachableError(nil)))

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: dir})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyOfflineEmptyDirBlocked() {
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  block-offline-access: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-empty-dir"
	suite.mock.EXPECT().
		IsDirEmpty(internal.IsDirEmptyOptions{Name: dir}).
		Return(false)

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: dir})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestIsDirEmptyOfflineNonEmptyDir() {
	// Offline: attribute cache has entries -> not empty
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "offline-nonempty-dir"
	attrs := []*internal.ObjAttr{
		{Path: dir + "/file1", Name: "file1"},
	}
	suite.mock.EXPECT().
		IsDirEmpty(internal.IsDirEmptyOptions{Name: dir}).
		Return(false)
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: dir, Count: 1}).
		Return(attrs, "", &common.CloudUnreachableError{})

	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: dir})
	suite.assert.False(empty)
}

func (suite *fileCacheTestSuite) TestRenameDir() {
	defer suite.cleanupTest()

	// Setup
	src := "src"
	dst := "dst"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: src, Mode: 0777})
	suite.assert.NoError(err)
	path := src + "/file"
	for i := range 5 {
		handle, err := suite.fileCache.CreateFile(
			internal.CreateFileOptions{Name: path + strconv.Itoa(i), Mode: 0777},
		)
		suite.assert.NoError(err)
		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
		suite.assert.NoError(err)
	}
	// The file (and directory) is in the cache and storage (see TestCreateFileInDirCreateEmptyFile)

	// Rename the directory
	err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// src directory should not exist in local filesystem
	suite.assert.NoDirExists(filepath.Join(suite.cache_path, src))
	// dst directory should exist and have contents from src
	dstEntries, err := os.ReadDir(filepath.Join(suite.cache_path, dst))
	suite.assert.NoError(err)
	suite.assert.Len(dstEntries, 5)
	for i, entry := range dstEntries {
		suite.assert.Equal("file"+strconv.Itoa(i), entry.Name())
	}
}

func (suite *fileCacheTestSuite) TestRenameDirOfflineFullyCached() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	src := "offline-rename-dir-src"
	dst := "offline-rename-dir-dst"
	file1 := src + "/file1"
	file2 := src + "/file2"

	err := os.MkdirAll(filepath.Join(suite.cache_path, src), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(filepath.Join(suite.cache_path, file1), []byte("f1"), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(filepath.Join(suite.cache_path, file2), []byte("f2"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.addPendingOp(file1, pendingFlags{})

	cloudAttrs := []*internal.ObjAttr{
		{Path: file1, Name: "file1"},
		{Path: file2, Name: "file2"},
	}
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: src, Token: ""}).
		Return(cloudAttrs, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().
		RenameDir(internal.RenameDirOptions{Src: src, Dst: dst}).
		Return(&common.CloudUnreachableError{})

	err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)

	suite.assert.NoDirExists(filepath.Join(suite.cache_path, src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, dst, "file1"))
	suite.assert.FileExists(filepath.Join(suite.cache_path, dst, "file2"))

	opSrc, srcFound := suite.fileCache.pendingOps.Load(file1)
	suite.assert.True(srcFound, "Src file deletion should be queued after offline directory rename")
	if srcFound {
		suite.assert.True(opSrc.(pendingFlags).isDeletion)
	}

	opDst, dstFound := suite.fileCache.pendingOps.Load(dst + "/file1")
	suite.assert.True(dstFound, "Dst file creation should be queued after offline directory rename")
	if dstFound {
		suite.assert.False(opDst.(pendingFlags).isDeletion)
	}
}

func (suite *fileCacheTestSuite) TestRenameDirOfflineNotFullyCached() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	src := "offline-rename-dir-incomplete-src"
	dst := "offline-rename-dir-incomplete-dst"
	localFile := src + "/filez"
	file1 := src + "/file1"
	file2 := src + "/file2"

	err := os.MkdirAll(filepath.Join(suite.cache_path, src), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(filepath.Join(suite.cache_path, localFile), []byte("cached-only-one"), 0777)
	suite.assert.NoError(err)

	cloudAttrs := []*internal.ObjAttr{
		{Path: file1, Name: "file1"},
		{Path: file2, Name: "file2"},
	}
	suite.mock.EXPECT().
		StreamDir(internal.StreamDirOptions{Name: src, Token: ""}).
		Return(cloudAttrs, "", &common.CloudUnreachableError{})
	suite.mock.EXPECT().
		RenameDir(internal.RenameDirOptions{Src: src, Dst: dst}).
		Return(&common.CloudUnreachableError{})

	err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: src, Dst: dst})
	suite.assert.Error(err)
	suite.assert.ErrorIs(err, &common.CloudUnreachableError{})

	suite.assert.FileExists(filepath.Join(suite.cache_path, localFile))
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, dst, "file1"))

	_, foundDst := suite.fileCache.pendingOps.Load(dst + "/file1")
	suite.assert.False(
		foundDst,
		"No destination pending op should exist when offline directory rename is blocked",
	)
}

// Combined test for all three cases
func (suite *fileCacheTestSuite) TestRenameDirOpenFile() {
	defer suite.cleanupTest()

	// Setup
	srcDir := "src"
	dstDir := "dst"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: srcDir, Mode: 0777})
	suite.assert.NoError(err)
	//
	// Case 1
	case1src := srcDir + "/fileCase1"
	case1dst := dstDir + "/fileCase1"
	// create file in cloud
	tempHandle, _ := suite.loopback.CreateFile(
		internal.CreateFileOptions{Name: case1src, Mode: 0777},
	)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: tempHandle})
	suite.assert.NoError(err)
	// open file for writing
	handle1, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: case1src, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	handlemap.Add(handle1)
	// Path should not be in the file cache (lazy open)
	suite.assert.NoFileExists(suite.cache_path + "/" + case1src)
	//
	// Case 2
	case2src := srcDir + "/fileCase2"
	case2dst := dstDir + "/fileCase2"
	// create source file
	handle2, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: case2src, Mode: 0666},
	)
	suite.assert.NoError(err)
	handlemap.Add(handle2)
	// Path should only be in the file cache
	suite.assert.FileExists(suite.cache_path + "/" + case2src)
	suite.assert.NoFileExists(suite.fake_storage_path + "/" + case2src)
	//
	// Case 3
	case3src := srcDir + "/fileCase3"
	case3dst := dstDir + "/fileCase3"
	// create source file
	handle3, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: case3src, Mode: 0666})
	handlemap.Add(handle3)
	// Path should be in the file cache
	suite.assert.FileExists(suite.cache_path + "/" + case3src)
	// write and flush to cloud
	initialData := []byte("initialData")
	n, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle3,
		Data:   initialData,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(initialData), n)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{
		Handle: handle3,
	})
	suite.assert.NoError(err)
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, case3src))

	// Test: Rename the directory
	err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: srcDir, Dst: dstDir})
	suite.assert.NoError(err)
	//
	// Case 1
	// rename succeeded in cloud
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, case1src))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, case1dst))
	// still in lazy open state
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, case1src))
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, case1dst))
	//
	// Case 2
	// local rename succeeded
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, case2src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, case2dst))
	// file still in case 2
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, case2src))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, case2dst))
	//
	// Case 3
	// local rename succeeded
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, case3src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, case3dst))
	// cloud rename succeeded
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, case3src))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, case3dst))

	// Test: write new data
	data := []byte("newdata")
	//
	// Case 1
	// write to file handle
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle1,
		Data:   data,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)
	// open is completed (file is downloaded), and writes go to the correct file
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, case1src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, case1dst))
	//
	// Case 2
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle2,
		Data:   data,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)
	//
	// Case 3
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle3,
		Data:   data,
		Offset: int64(len(initialData)),
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)

	// Test: Close handle
	//
	// Case 1
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle1,
	})
	suite.assert.NoError(err)
	// check cloud data
	dstData, err := os.ReadFile(path.Join(suite.fake_storage_path, case1dst))
	suite.assert.NoError(err)
	suite.assert.Equal(data, dstData)
	//
	// Case 2
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle2,
	})
	suite.assert.NoError(err)
	// check cloud data
	dstData, err = os.ReadFile(path.Join(suite.fake_storage_path, case2dst))
	suite.assert.NoError(err)
	suite.assert.Equal(data, dstData)
	//
	// Case 3
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle3,
	})
	suite.assert.NoError(err)
	// check cloud data
	dstData, err = os.ReadFile(path.Join(suite.fake_storage_path, case3dst))
	suite.assert.NoError(err)
	suite.assert.Equal(append(initialData, data...), dstData)
}

func (suite *fileCacheTestSuite) TestCreateFile() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file1"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in cloud storage

	// Path should be added to the file cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestCreateFileOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-create-file"
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, &common.CloudUnreachableError{})

	h, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	suite.assert.True(h.Dirty(), "Handle should be dirty for local-only file creation")
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))

	op, exists := suite.fileCache.pendingOps.Load(path)
	suite.assert.True(exists, "File should be queued in pendingOps while offline")
	suite.assert.Equal(pendingFlags{}, op)
}

func (suite *fileCacheTestSuite) TestCreateFileOfflineBlocked() {
	// enable mock component and disable offline access
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  block-offline-access: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-blocked-create-file"
	h, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.Error(err)
	suite.assert.Nil(h)
	suite.assert.ErrorIs(err, &common.CloudUnreachableError{})
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, path))

	_, exists := suite.fileCache.pendingOps.Load(path)
	suite.assert.False(exists, "File should not be queued when offline access is blocked")
}

func (suite *fileCacheTestSuite) TestCreateFileWithNoPerm() {
	if runtime.GOOS == "windows" {
		defer suite.cleanupTest()
		// Default is to not create empty files on create file to support immutable storage.
		path := "file1"
		options := internal.CreateFileOptions{Name: path, Mode: 0444}
		f, err := suite.fileCache.CreateFile(options)
		suite.assert.NoError(err)
		suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

		// Path should be added to the file cache
		suite.assert.FileExists(suite.cache_path + "/" + path)
		// Path should not be in fake storage
		suite.assert.NoFileExists(suite.fake_storage_path + "/" + path)
		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
		suite.assert.NoError(err)
		info, _ := os.Stat(suite.cache_path + "/" + path)
		// On Windows, cacheFileMode replaces the requested mode with defaultPermission;
		// a writable file is reported as 0666 by os.Stat.
		suite.assert.Equal(info.Mode(), os.FileMode(0666))
	} else {
		defer suite.cleanupTest()
		// Default is to not create empty files on create file to support immutable storage.
		path := "file1"
		options := internal.CreateFileOptions{Name: path, Mode: 0000}
		f, err := suite.fileCache.CreateFile(options)
		suite.assert.NoError(err)
		suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

		// Path should be added to the file cache
		suite.assert.FileExists(suite.cache_path + "/" + path)
		// Path should not be in fake storage
		suite.assert.NoFileExists(suite.fake_storage_path + "/" + path)
		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
		suite.assert.NoError(err)
		info, _ := os.Stat(suite.cache_path + "/" + path)
		suite.assert.Equal(info.Mode(), os.FileMode(0000))
	}
}

func (suite *fileCacheTestSuite) TestCreateFileWithWritePerm() {
	if runtime.GOOS == "windows" {
		defer suite.cleanupTest()
		// Default is to not create empty files on create file to support immutable storage.
		path := "file1"
		options := internal.CreateFileOptions{Name: path, Mode: 0444}
		f, err := suite.fileCache.CreateFile(options)
		suite.assert.NoError(err)
		suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

		err = os.Chmod(suite.cache_path+"/"+path, 0666)
		suite.assert.NoError(err)

		// Path should be added to the file cache
		suite.assert.FileExists(suite.cache_path + "/" + path)
		// Path should not be in fake storage
		suite.assert.NoFileExists(suite.fake_storage_path + "/" + path)
		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
		suite.assert.NoError(err)
		info, _ := os.Stat(suite.cache_path + "/" + path)
		suite.assert.Equal(info.Mode(), fs.FileMode(0666))
	} else {
		defer suite.cleanupTest()
		// Default is to not create empty files on create file to support immutable storage.
		path := "file1"
		options := internal.CreateFileOptions{Name: path, Mode: 0222}
		f, err := suite.fileCache.CreateFile(options)
		suite.assert.NoError(err)
		suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in storage

		err = os.Chmod(suite.cache_path+"/"+path, 0331)
		suite.assert.NoError(err)

		// Path should be added to the file cache
		suite.assert.FileExists(suite.cache_path + "/" + path)
		// Path should not be in fake storage
		suite.assert.NoFileExists(suite.fake_storage_path + "/" + path)
		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
		suite.assert.NoError(err)
		info, _ := os.Stat(suite.cache_path + "/" + path)
		suite.assert.Equal(info.Mode(), fs.FileMode(0331))
	}
}

func (suite *fileCacheTestSuite) TestCreateFileInDir() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	dir := "dir"
	path := dir + "/file"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.True(f.Dirty()) // Handle should be dirty since it was not created in cloud storage

	// Path should be added to the file cache, including directory
	suite.assert.DirExists(filepath.Join(suite.cache_path, dir))
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestCreateFileCreateEmptyFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Configure to create empty files so we create the file in cloud storage
	createEmptyFile := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		createEmptyFile,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file2"
	options := internal.CreateFileOptions{Name: path}
	f, err := suite.fileCache.CreateFile(options)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty()) // Handle should not be dirty since it was written to storage

	// Path should be added to the file cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestCreateFileInDirCreateEmptyFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Configure to create empty files so we create the file in cloud storage
	createEmptyFile := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		createEmptyFile,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	dir := "dir"
	path := dir + "/file"
	err := suite.fileCache.CreateDir(internal.CreateDirOptions{Name: dir, Mode: 0777})
	suite.assert.NoError(err)
	f, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.False(
		f.Dirty(),
	) // Handle should be dirty since it was not created in cloud storage

	// Path should be added to the file cache, including directory
	suite.assert.DirExists(filepath.Join(suite.cache_path, dir))
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// Path should be in fake storage, including directory
	suite.assert.DirExists(filepath.Join(suite.fake_storage_path, dir))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestChmodNonexistentCreateEmptyFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Set flag high to test bugfix
	createEmptyFile := true
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  create-empty-file: %t\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		createEmptyFile,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file"
	err := suite.fileCache.Chmod(internal.ChmodOptions{Name: path, Mode: 0777})
	suite.assert.ErrorIs(err, os.ErrNotExist)
}

func (suite *fileCacheTestSuite) TestSyncFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file3"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)

	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, file))

	// Sync the File
	err = suite.fileCache.SyncFile(internal.SyncFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())

	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file))
	// Check that fake_storage updated with data
	d, _ := os.ReadFile(filepath.Join(suite.fake_storage_path, file))
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestDeleteFile() {
	defer suite.cleanupTest()
	path := "file4"

	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Path should not be in file cache
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, path))
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestDeleteOpenFileCase1() {
	defer suite.cleanupTest()
	path := "file"

	// setup
	// Create file directly in "fake_storage" and open in case 1 (lazy open)
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})

	// Test
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))

	// cleanup
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

// Case 2 Test cover when the file does not exist in cloud storage but it exists in the local cache.
// This can happen if createEmptyFile is false and the file hasn't been flushed yet.
func (suite *fileCacheTestSuite) TestDeleteOpenFileCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file5"
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)

	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)

	// Path should not be in local cache (the delete succeeded)
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, path))
	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestDeleteFileError() {
	defer suite.cleanupTest()
	path := "file6"
	err := suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.ENOENT, err)
}

func (suite *fileCacheTestSuite) TestDeleteFileOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-delete-file"
	localPath := filepath.Join(suite.cache_path, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("cached data"), 0777)
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		DeleteFile(internal.DeleteFileOptions{Name: path}).
		Return(&common.CloudUnreachableError{})
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.NoError(err)
	suite.assert.NoFileExists(localPath)

	op, exists := suite.fileCache.pendingOps.Load(path)
	suite.assert.True(exists, "File should be queued in pendingOps for deferred deletion")
	suite.assert.Equal(pendingFlags{isDeletion: true}, op)
}

func (suite *fileCacheTestSuite) TestDeleteFileOfflineBlocked() {
	// enable mock component and disable offline access
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  block-offline-access: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-blocked-delete-file"
	localPath := filepath.Join(suite.cache_path, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("cached data"), 0777)
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		DeleteFile(internal.DeleteFileOptions{Name: path}).
		Return(&common.CloudUnreachableError{})
	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: path})
	suite.assert.Error(err)
	suite.assert.ErrorIs(err, &common.CloudUnreachableError{})
	suite.assert.FileExists(localPath)

	_, exists := suite.fileCache.pendingOps.Load(path)
	suite.assert.False(exists, "File should not be queued when offline access is blocked")
}

func (suite *fileCacheTestSuite) TestOpenFileNotInCache() {
	defer suite.cleanupTest()
	path := "file7"
	handle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.loopback.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, err = suite.fileCache.OpenFile(
		internal.OpenFileOptions{
			Name:  path,
			Flags: os.O_RDWR,
			Mode:  suite.fileCache.defaultPermission,
		},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())

	// File should not exist in cache
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, path))
}

func (suite *fileCacheTestSuite) TestOpenFileInCache() {
	defer suite.cleanupTest()
	path := "file8"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Download is required
	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	suite.assert.False(handle.Dirty())

	// File should exist in cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
}

func (suite *fileCacheTestSuite) TestOpenFileOfflineCachedData() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-open-cached"
	localPath := filepath.Join(suite.cache_path, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("cached data"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.policy.CacheValid(localPath)

	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, &common.CloudUnreachableError{}).
		AnyTimes()

	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)
	suite.assert.Equal(path, handle.Path)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestOpenFileOfflineMissingData() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-open-missing"
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, &common.CloudUnreachableError{}).
		AnyTimes()

	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY, Mode: 0777},
	)
	suite.assert.Error(err)
	suite.assert.Nil(handle)
	suite.assert.ErrorIs(err, &common.CloudUnreachableError{})

	// A failed open must not leak a handle reference, otherwise the LRU policy
	// would never be able to evict this file.
	flock := suite.fileCache.fileLocks.Get(path)
	suite.assert.Zero(flock.Count())
}

func (suite *fileCacheTestSuite) TestOpenFileOfflineMissingAttrsWithOverwrite() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	path := "offline-open-overwrite-no-attrs"
	noCachedDataErr := &common.NoCachedDataError{
		Message:    "no cached metadata",
		CacheError: &common.CloudUnreachableError{},
	}
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, noCachedDataErr).
		AnyTimes()

	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR | os.O_TRUNC, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)

	data := []byte("overwrite while offline")
	n, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)

	localData, err := os.ReadFile(filepath.Join(suite.cache_path, path))
	suite.assert.NoError(err)
	suite.assert.Equal(data, localData)

	// Keep this test focused on branch selection and local write behavior.
	// Close the fd directly and avoid ReleaseFile/upload behavior in mock mode.
	f := handle.GetFileObject()
	if f != nil {
		err = f.Close()
		suite.assert.NoError(err)
	}
}

func (suite *fileCacheTestSuite) TestOpenCreateGetAttr() {
	defer suite.cleanupTest()
	path := "file8a"

	// we report file does not exist before it is created
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: path})
	suite.assert.Nil(attr)
	suite.assert.ErrorIs(err, os.ErrNotExist)
	// since it does not exist, we allow the file to be created using OpenFile
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_CREATE, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(path, handle.Path)
	// we should report that the file exists now
	attr, err = suite.fileCache.GetAttr(internal.GetAttrOptions{Name: path})
	suite.assert.NoError(err)
	suite.NotNil(attr)
}

func (suite *fileCacheTestSuite) TestReleaseFileOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	// Create a file in the local cache to simulate a previous download
	path := "release-offline-file"
	localPath := filepath.Join(suite.cache_path, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("cached data"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.policy.CacheValid(localPath)

	// GetAttr fails: cloud is unreachable
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, &common.CloudUnreachableError{}).
		AnyTimes()

	// Open the file while offline (succeeds from local cache)
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)

	// Write data to make the handle dirty
	data := []byte("new data written offline")
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	// Upload attempt fails (still offline)
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(&common.CloudUnreachableError{})

	// ReleaseFile should succeed: upload is deferred to pendingOps
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// The file should be queued for later upload
	_, pending := suite.fileCache.pendingOps.Load(path)
	suite.assert.True(pending, "dirty file should be queued for upload when released offline")
}

func (suite *fileCacheTestSuite) TestReleaseFileUploadFailureQueued() {
	suite.cleanupTest()
	connected := suite.setupMockWithConnection(fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  block-offline-access: true",
		suite.cache_path,
	))
	defer suite.cleanupTest()

	name := "release-upload-failure"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("unsynced data")},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	// keep the pending-op worker from retrying the upload
	connected.Store(false)
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.EIO)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.ErrorIs(err, syscall.EIO)

	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(pending, "failed upload on close should be queued for retry")
	flock := suite.fileCache.fileLocks.Get(name)
	suite.assert.Zero(flock.Count())
	suite.assert.Zero(flock.DirtyCount())
	suite.assert.ErrorIs(handle.GetFileObject().Close(), os.ErrClosed)
}

func (suite *fileCacheTestSuite) TestReleaseFileEnospcNotQueued() {
	suite.cleanupTest()
	connected := suite.setupMockWithConnection(
		fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true", suite.cache_path),
	)
	defer suite.cleanupTest()

	name := "release-enospc"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("unsynced data")},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	connected.Store(false)
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.ENOSPC)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.ErrorIs(err, syscall.ENOSPC)

	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.False(pending, "ENOSPC on close should be returned, not retried")
	flock := suite.fileCache.fileLocks.Get(name)
	suite.assert.Zero(flock.Count())
	suite.assert.Zero(flock.DirtyCount())
	suite.assert.ErrorIs(handle.GetFileObject().Close(), os.ErrClosed)
}

func (suite *fileCacheTestSuite) TestSyncFileUploadFailureNotQueued() {
	// enable mock component, with offline access disabled
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  block-offline-access: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "sync-upload-failure"
	f, err := os.OpenFile(
		filepath.Join(suite.cache_path, name),
		os.O_RDWR|os.O_CREATE|os.O_TRUNC,
		0777,
	)
	suite.assert.NoError(err)
	defer f.Close()
	_, err = f.Write([]byte("unsynced data"))
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(name)
	handle.SetFileObject(f)
	handle.SetDirty(suite.fileCache.fileLocks)

	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(&common.CloudUnreachableError{})

	err = suite.fileCache.SyncFile(internal.SyncFileOptions{Handle: handle})
	suite.assert.Error(err)

	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.False(pending, "fsync failure should not queue a retry while the handle is open")
	suite.assert.True(handle.Dirty(), "handle should stay dirty so close retries the upload")
}

func (suite *fileCacheTestSuite) TestOfflineToConnected() {
	// Set up mock manually so CloudConnected can change during the test
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.assert = assert.New(suite.T())
	err := config.ReadConfigFromReader(strings.NewReader(defaultConfig))
	suite.assert.NoError(err)
	suite.mockCtrl = gomock.NewController(suite.T())
	suite.mock = internal.NewMockComponent(suite.mockCtrl)
	suite.fileCache = newTestFileCache(suite.mock)
	suite.useMock = true

	var connected atomic.Bool
	connected.Store(false)
	suite.mock.EXPECT().CloudConnected().AnyTimes().DoAndReturn(func() bool {
		return connected.Load()
	})

	err = suite.fileCache.Start(context.Background())
	suite.assert.NoError(err)
	defer suite.cleanupTest()

	// Create a file in the local cache to simulate a previous download
	path := "offline-to-connected-file"
	localPath := filepath.Join(suite.cache_path, path)
	err = os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("initial cached data"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.policy.CacheValid(localPath)

	// GetAttr always returns offline error for this test
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: path}).
		Return(nil, &common.CloudUnreachableError{}).
		AnyTimes()

	// Open the file while offline: succeeds from local cache
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: path, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)

	// Simulate connection restored
	connected.Store(true)

	// Write to the file (now connected, but write is purely local)
	newData := []byte("written after reconnect")
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: newData},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())

	// Upload succeeds (now connected)
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(nil)

	// Release should upload successfully
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty(), "handle should be clean after successful upload")

	// File should not be in pendingOps after a successful upload
	_, pending := suite.fileCache.pendingOps.Load(path)
	suite.assert.False(pending, "file should not be queued after successful upload on reconnect")
}

func (suite *fileCacheTestSuite) TestConnectedToOffline() {
	// Set up mock manually so CloudConnected can change during the test
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.assert = assert.New(suite.T())
	err := config.ReadConfigFromReader(strings.NewReader(defaultConfig))
	suite.assert.NoError(err)
	suite.mockCtrl = gomock.NewController(suite.T())
	suite.mock = internal.NewMockComponent(suite.mockCtrl)
	suite.fileCache = newTestFileCache(suite.mock)
	suite.useMock = true

	var connected atomic.Bool
	connected.Store(true)
	suite.mock.EXPECT().CloudConnected().AnyTimes().DoAndReturn(func() bool {
		return connected.Load()
	})

	err = suite.fileCache.Start(context.Background())
	suite.assert.NoError(err)
	defer suite.cleanupTest()

	// --- Lazy-open file: exists in cloud but not in local cache ---
	// When opened while connected, download is deferred (lazy open).
	// When accessed after going offline, the open should fail.
	// When closed while offline, it should succeed without error.
	lazyPath := "connected-to-offline-lazy"
	lazyAttr := &internal.ObjAttr{Path: lazyPath, Size: 10, Mtime: time.Now()}
	// First GetAttr call (during OpenFile): cloud is reachable
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: lazyPath}).
		Return(lazyAttr, nil).
		Times(1)
	// Subsequent GetAttr calls (during deferred open attempts while offline)
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: lazyPath}).
		Return(nil, &common.CloudUnreachableError{}).
		AnyTimes()

	lazyHandle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: lazyPath, Flags: os.O_RDONLY, Mode: 0444},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(lazyHandle)
	// File was not downloaded: still in lazy open state
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, lazyPath))

	// --- Completely-open file: already cached locally ---
	// When opened while connected, it opens immediately from local cache.
	openPath := "connected-to-offline-open"
	openLocalPath := filepath.Join(suite.cache_path, openPath)
	err = os.MkdirAll(filepath.Dir(openLocalPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(openLocalPath, []byte("cached content"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.policy.CacheValid(openLocalPath)

	openAttr := &internal.ObjAttr{Path: openPath, Size: 14, Mtime: time.Now()}
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: openPath}).
		Return(openAttr, nil).
		AnyTimes()

	openHandle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: openPath, Flags: os.O_RDWR, Mode: 0644},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(openHandle)
	suite.assert.FileExists(openLocalPath)

	// Simulate connection drop
	connected.Store(false)

	// Access the lazy-open file: should fail (data unavailable offline)
	buf := make([]byte, 10)
	_, err = suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: lazyHandle, Offset: 0, Data: buf},
	)
	suite.assert.Error(err, "read on lazy-open file should fail when going offline")

	// Close the lazy-open file: should succeed with no error even while offline
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: lazyHandle})
	suite.assert.NoError(err, "releasing a lazy-open file should succeed even when offline")

	// Access the completely-open file: should still succeed (local data is available)
	n, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: openHandle, Offset: 0, Data: buf},
	)
	suite.assert.NoError(err, "read from completely-open file should succeed when offline")
	suite.assert.Positive(n)

	// Write to the completely-open file while offline
	newData := []byte("offline write")
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: openHandle, Offset: 0, Data: newData},
	)
	suite.assert.NoError(err)
	suite.assert.True(openHandle.Dirty())

	// Release should succeed: upload is deferred to pendingOps
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(&common.CloudUnreachableError{})
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err, "releasing a completely-open file should succeed when offline")

	// The dirty file should be queued for upload
	_, pending := suite.fileCache.pendingOps.Load(openPath)
	suite.assert.True(pending, "dirty file should be queued for upload when released offline")
}

func (suite *fileCacheTestSuite) TestCloseFileAndEvict() {
	defer suite.cleanupTest()
	suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)

	path := "file10"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	// The file is in the cache but not in cloud storage (see TestCreateFileInDirCreateEmptyFile)

	// CloseFile
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// File should be in cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// File should be in cloud storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))

	time.Sleep(minimumFileCacheTimeout * time.Second)
	// loop until file does not exist - done due to async nature of eviction
	_, err = os.Stat(filepath.Join(suite.cache_path, path))
	for i := 0; i < 30*minimumFileCacheTimeout && !os.IsNotExist(err); i++ {
		time.Sleep(100 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.cache_path, path))
	}

	// File should not be in cache
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, path))
	// File should be invalidated
	suite.assert.False(suite.fileCache.policy.IsCached(filepath.Join(suite.cache_path, path)))
	// File should be in cloud storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))
}

func (suite *fileCacheTestSuite) TestOpenCloseHandleCount() {
	defer suite.cleanupTest()
	// Setup
	file := "file11"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// check that flock handle count is correct
	flock := suite.fileCache.fileLocks.Get(file)
	suite.assert.Zero(flock.Count())
}

func (suite *fileCacheTestSuite) TestOpenFileErrorDoesNotLeakHandleCount() {
	defer suite.cleanupTest()

	file := "file_open_fail"
	localPath := filepath.Join(suite.cache_path, file)
	err := os.MkdirAll(localPath, 0777)
	suite.assert.NoError(err)

	// Use an invalid flag combination to force an error
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: file, Flags: os.O_RDWR | os.O_TRUNC, Mode: 0777},
	)
	suite.assert.Error(err)
	suite.assert.Nil(handle)

	// a failed open must not increment the handle count
	flock := suite.fileCache.fileLocks.Get(file)
	suite.assert.Zero(flock.Count())
}

func (suite *fileCacheTestSuite) TestOpenPreventsEviction() {
	defer suite.cleanupTest()

	suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)

	// Setup
	path := "file12"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	// File should be in cache and cloud storage
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))

	// Open file (this should prevent eviction)
	handle, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0777})
	suite.assert.NoError(err)

	// wait until file would be evicted (if not for being opened)
	time.Sleep(2*minimumFileCacheTimeout*time.Second + 100*time.Millisecond)

	// File should still be in cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	suite.assert.True(suite.fileCache.policy.IsCached(filepath.Join(suite.cache_path, path)))

	// cleanup
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestReadInBufferEmpty() {
	defer suite.cleanupTest()
	// Setup
	file := "file15"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	data := make([]byte, 0)
	length, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(0, length)
	suite.assert.Empty(data)
}

func (suite *fileCacheTestSuite) TestReadInBufferNoFlush() {
	defer suite.cleanupTest()
	// Setup
	file := "file16"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	length, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)
}

func (suite *fileCacheTestSuite) TestReadInBuffer() {
	defer suite.cleanupTest()
	// Setup
	file := "file17"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	length, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(data, output)
	suite.assert.Equal(len(data), length)
}

func (suite *fileCacheTestSuite) TestReadInBufferConcurrentSameHandle() {
	defer suite.cleanupTest()
	file := "file_concurrent_read"
	data := []byte("test data")
	err := os.WriteFile(filepath.Join(suite.fake_storage_path, file), data, 0777)
	suite.assert.NoError(err)
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: file, Flags: os.O_RDONLY, Mode: 0777},
	)
	suite.assert.NoError(err)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			output := make([]byte, len(data))
			for range 200 {
				n, err := suite.fileCache.ReadInBuffer(
					&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output},
				)
				suite.assert.NoError(err)
				suite.assert.Equal(len(data), n)
			}
		})
	}
	wg.Wait()
	suite.assert.Equal(uint64(1600), handle.OptCnt.Load())

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

// The first reads of a lazily opened file race with the open that downloads it. Like libfuse,
// readers use the file object directly once the handle is marked Cached.
func (suite *fileCacheTestSuite) TestConcurrentFirstReadsOfLazyOpenedFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	configContent := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: false\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	data := []byte("lazily opened data")
	for i := range 50 {
		name := fmt.Sprintf("lazy_open_%d.txt", i)
		err := os.WriteFile(filepath.Join(suite.fake_storage_path, name), data, 0777)
		suite.assert.NoError(err)
		handle, err := suite.fileCache.OpenFile(
			internal.OpenFileOptions{Name: name, Flags: os.O_RDONLY, Mode: 0777},
		)
		suite.assert.NoError(err)
		suite.assert.False(handle.Cached())

		// readers that find the handle marked Cached read its file object directly
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				for !handle.Cached() {
					runtime.Gosched()
				}
				buf := make([]byte, len(data))
				n, err := handle.FObj.ReadAt(buf, 0)
				suite.assert.NoError(err)
				suite.assert.Equal(len(data), n)
			})
		}
		// the first read through file cache completes the lazy open
		buf := make([]byte, len(data))
		n, err := suite.fileCache.ReadInBuffer(
			&internal.ReadInBufferOptions{Handle: handle, Data: buf},
		)
		suite.assert.NoError(err)
		suite.assert.Equal(len(data), n)
		wg.Wait()

		err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
		suite.assert.NoError(err)
	}
}

func (suite *fileCacheTestSuite) TestReadInBufferErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file18"
	handle := handlemap.NewHandle(file)
	length, err := suite.fileCache.ReadInBuffer(&internal.ReadInBufferOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, length)
}

func (suite *fileCacheTestSuite) TestWriteFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file19"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	handle.Flags.Clear(
		handlemap.HandleFlagDirty,
	) // Technically create file will mark it as dirty, we just want to check write file updates the dirty flag, so temporarily set this to false
	testData := "test data"
	data := []byte(testData)
	length, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)

	suite.assert.NoError(err)
	suite.assert.Equal(len(data), length)
	suite.assert.Equal(uint64(1), handle.OptCnt.Load())
	// Check that the local cache updated with data
	d, _ := os.ReadFile(filepath.Join(suite.cache_path, file))
	suite.assert.Equal(data, d)
	suite.assert.True(handle.Dirty())
}

func (suite *fileCacheTestSuite) TestWriteFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file20"
	handle := handlemap.NewHandle(file)
	bytesWrittength, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
	suite.assert.Equal(0, bytesWrittength)
}

func (suite *fileCacheTestSuite) TestFlushFileEmpty() {
	defer suite.cleanupTest()
	// Setup
	file := "file21"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})

	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, file))

	// Flush the Empty File
	err := suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())

	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file))
}

func (suite *fileCacheTestSuite) TestFlushFile() {
	defer suite.cleanupTest()
	// Setup
	file := "file22"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)

	// Path should not be in fake storage
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, file))

	// Flush the Empty File
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())

	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file))
	// Check that fake_storage updated with data
	d, _ := os.ReadFile(filepath.Join(suite.fake_storage_path, file))
	suite.assert.Equal(data, d)
}

func (suite *fileCacheTestSuite) TestFlushFileOffline() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	file := "offline-flush-file"
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: file}).
		Return(nil, &common.CloudUnreachableError{})

	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	data := []byte("offline flush data")
	bytesWritten, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), bytesWritten)

	suite.mock.EXPECT().
		CopyFromFile(gomock.Any()).
		Return(&common.CloudUnreachableError{})

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	localData, err := os.ReadFile(filepath.Join(suite.cache_path, file))
	suite.assert.NoError(err)
	suite.assert.Equal(data, localData)

	op, exists := suite.fileCache.pendingOps.Load(file)
	suite.assert.True(exists, "File should be queued in pendingOps for deferred upload")
	if exists {
		suite.assert.Equal(pendingFlags{}, op)
	}
}

func (suite *fileCacheTestSuite) TestFlushFileNoRetryOnEnospc() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	file := "enospc-flush-file"
	localPath := filepath.Join(suite.cache_path, file)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	f, err := os.OpenFile(localPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0777)
	suite.assert.NoError(err)
	_, err = f.Write([]byte("enospc flush data"))
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(file)
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	defer f.Close()

	suite.mock.EXPECT().
		CopyFromFile(gomock.Any()).
		Return(syscall.ENOSPC)

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.ErrorIs(err, syscall.ENOSPC)

	_, exists := suite.fileCache.pendingOps.Load(file)
	suite.assert.False(exists, "ENOSPC should not be queued in pendingOps")
	suite.assert.True(handle.Dirty(), "ENOSPC should keep handle dirty")
}

func (suite *fileCacheTestSuite) TestFlushFileErrorBadFd() {
	defer suite.cleanupTest()
	// Setup
	file := "file23"
	handle := handlemap.NewHandle(file)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	err := suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.Error(err)
	suite.assert.EqualValues(syscall.EBADF, err)
}

func (suite *fileCacheTestSuite) TestCronOffToONUpload() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	// Schedule 3 seconds in the future to allow setup and file creation time
	now := time.Now()
	startSecond := (now.Second() + 3) % 60
	cronExpr := fmt.Sprintf("%d * * * * *", startSecond)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "Test"
      cron: %s
      duration: "30s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		suite.fake_storage_path,
	)

	// Setup the file cache with this configuration
	suite.setupTestHelper(configContent)

	file := "simple_scheduledlol.txt"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	data := []byte("simple scheduled upload test data")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	suite.assert.FileExists(filepath.Join(suite.cache_path, file))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, file))

	_, exists := suite.fileCache.pendingOps.Load(file)
	suite.assert.True(exists, "File should be in pendingOps after creation")

	// Wait until the cron window starts, then poll for the upload
	windowStart := now.Truncate(time.Minute).Add(time.Duration(startSecond) * time.Second)
	if windowStart.Before(now) {
		windowStart = windowStart.Add(time.Minute)
	}
	time.Sleep(time.Until(windowStart) + 100*time.Millisecond)

	_, err = os.Stat(filepath.Join(suite.fake_storage_path, file))
	for i := 0; i < 300 && os.IsNotExist(err); i++ {
		time.Sleep(20 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.fake_storage_path, file))
	}
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file))
	_, exists = suite.fileCache.pendingOps.Load(file)
	for i := 0; i < 300 && exists; i++ {
		time.Sleep(20 * time.Millisecond)
		_, exists = suite.fileCache.pendingOps.Load(file)
	}
	suite.assert.False(exists, "File should have been removed from pendingOps after upload")
}

func (suite *fileCacheTestSuite) TestCronOnToOFFUpload() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	// Schedule for 3 seconds in the future to allow setup time
	now := time.Now()
	startSecond := (now.Second() + 3) % 60
	duration := 4 * time.Second
	cronExpr := fmt.Sprintf("%d * * * * *", startSecond)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "Test"
      cron: %s
      duration: "%ds"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		int(duration.Seconds()),
		suite.fake_storage_path,
	)

	// Setup the file cache with this configuration
	suite.setupTestHelper(configContent)

	// Wait for the upload window to start
	windowStart := now.Truncate(time.Minute).Add(time.Duration(startSecond) * time.Second)
	if windowStart.Before(now) {
		windowStart = windowStart.Add(time.Minute)
	}
	time.Sleep(time.Until(windowStart) + 100*time.Millisecond)

	file1 := "scheduled_on_window.txt"
	handle1, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	data1 := []byte("file created during scheduler ON window")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle1, Data: data1})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle1})
	suite.assert.NoError(err)
	suite.assert.FileExists(filepath.Join(suite.cache_path, file1))

	_, err = os.Stat(filepath.Join(suite.fake_storage_path, file1))
	for i := 0; i < 300 && os.IsNotExist(err); i++ {
		time.Sleep(20 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.fake_storage_path, file1))
	}
	suite.FileExists(
		filepath.Join(suite.fake_storage_path, file1),
		"First file should be uploaded when scheduler is ON",
	)

	// wait until the window closes
	windowEnd := windowStart.Add(duration)
	if time.Now().Before(windowEnd) {
		time.Sleep(time.Until(windowEnd) + 100*time.Millisecond)
	}

	file2 := "scheduled_off_window.txt"
	handle2, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	data2 := []byte("file created during scheduler OFF window")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle2, Data: data2})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle2})
	suite.assert.NoError(err)
	suite.assert.FileExists(filepath.Join(suite.cache_path, file2))
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, file2))
	_, scheduled := suite.fileCache.pendingOps.Load(file2)
	suite.assert.True(scheduled, "File should be scheduled when scheduler is OFF")
}

// Back-to-back upload windows open and close while files are being flushed
func (suite *fileCacheTestSuite) TestScheduleWindowTransitionsDuringFlush() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "EverySecond"
      cron: "* * * * * *"
      duration: "1s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	deadline := time.Now().Add(3500 * time.Millisecond)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; time.Now().Before(deadline); i++ {
				name := fmt.Sprintf("window_flush_%d_%d.txt", w, i%10)
				handle, err := suite.fileCache.OpenFile(
					internal.OpenFileOptions{
						Name:  name,
						Flags: os.O_CREATE | os.O_RDWR,
						Mode:  0777,
					},
				)
				if !suite.assert.NoError(err) {
					return
				}
				_, err = suite.fileCache.WriteFile(
					&internal.WriteFileOptions{Handle: handle, Data: []byte("data")},
				)
				suite.assert.NoError(err)
				err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
				suite.assert.NoError(err)
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	wg.Wait()
}

// slowUploadComponent delays uploads so a test can stop the file cache mid-upload
type slowUploadComponent struct {
	internal.Component
	started  chan struct{}
	finished atomic.Bool
}

func (c *slowUploadComponent) CopyFromFile(options internal.CopyFromFileOptions) error {
	close(c.started)
	time.Sleep(500 * time.Millisecond)
	err := c.Component.CopyFromFile(options)
	c.finished.Store(true)
	return err
}

// Stop must wait for the pending-op worker, so an upload is not still running
// while the cache directory is cleaned up and the process shuts down
func (suite *fileCacheTestSuite) TestStopWaitsForPendingOpUpload() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	configContent := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	err := config.ReadConfigFromReader(strings.NewReader(configContent))
	suite.assert.NoError(err)
	suite.loopback = newLoopbackFS()
	slow := &slowUploadComponent{Component: suite.loopback, started: make(chan struct{})}
	suite.fileCache = newTestFileCache(slow)
	suite.assert.NoError(suite.loopback.Start(context.Background()))
	suite.assert.NoError(suite.fileCache.Start(context.Background()))

	name := "pending_upload.txt"
	err = os.WriteFile(filepath.Join(suite.cache_path, name), []byte("data"), 0777)
	suite.assert.NoError(err)
	flock := suite.fileCache.fileLocks.Get(name)
	flock.Lock()
	suite.fileCache.addPendingOp(name, pendingFlags{})
	flock.Unlock()

	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		suite.assert.Fail("pending upload never started")
	}
	suite.assert.NoError(suite.fileCache.Stop())
	suite.assert.True(slow.finished.Load(), "Stop returned while an upload was still running")

	// give the deferred cleanup a running file cache to stop
	suite.setupTestHelper(configContent)
}

func (suite *fileCacheTestSuite) TestStopQueuesOpenDirtyHandles() {
	defer suite.cleanupTest()

	name := "open_at_shutdown.txt"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: []byte("unsynced data")},
	)
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())
	handlemap.Add(handle)
	defer handlemap.Delete(handle.ID)
	defer handle.GetFileObject().Close()

	suite.assert.NoError(suite.fileCache.Stop())
	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(pending, "dirty handle open at shutdown should be queued for upload")

	// give the deferred cleanup a running file cache to stop
	suite.setupTestHelper(fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	))
}

func (suite *fileCacheTestSuite) TestNoScheduleAlwaysOn() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false

loopbackfs:
  path: %s`,
		suite.cache_path,
		suite.fake_storage_path,
	)

	suite.setupTestHelper(configContent)
	suite.assert.Empty(suite.fileCache.schedule, "Should have no schedule entries")

	file := "no_schedule_test.txt"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	data := []byte("testing default scheduler behavior")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file),
		"File should be uploaded immediately with no schedule (always-on mode)")
	// Poll until scheduleOps is cleared (accounts for slower CI workers)
	_, exists := suite.fileCache.pendingOps.Load(file)
	for i := 0; i < 300 && exists; i++ {
		_, exists = suite.fileCache.pendingOps.Load(file)
		time.Sleep(20 * time.Millisecond)
	}
	suite.assert.False(exists, "File should not be in pendingOps map")

	uploadedData, err := os.ReadFile(filepath.Join(suite.fake_storage_path, file))
	suite.assert.NoError(err)
	suite.assert.Equal(data, uploadedData, "Uploaded file content should match original")
}

func (suite *fileCacheTestSuite) TestRenamePendingOp() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	now := time.Now()
	second := (now.Second() + 30) % 60
	cronExpr := fmt.Sprintf("%d * * * * *", second)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "Test"
      cron: %s
      duration: "5s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	srcFile := "source_rename_test.txt"
	dstFile := "destination_rename_test.txt"

	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: srcFile, Mode: 0777})
	suite.assert.NoError(err)

	data := []byte("file to be renamed while in scheduler OFF state")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Check if the file exists(local and Cloud)(Local == True, Cloud == False)
	suite.assert.FileExists(filepath.Join(suite.cache_path, srcFile),
		"File should exist in local cache")
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, srcFile),
		"File should not exist in cloud storage when scheduler is OFF")

	// Check if file is in pendingOps with original name
	_, existsInSchedule := suite.fileCache.pendingOps.Load(srcFile)
	suite.assert.True(existsInSchedule, "File should be in pendingOps before rename")

	// Rename the file
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: srcFile, Dst: dstFile})
	suite.assert.NoError(err)

	// Verify renamed file paths
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, srcFile),
		"Source file should not exist in local cache after rename")
	suite.assert.FileExists(filepath.Join(suite.cache_path, dstFile),
		"Destination file should exist in local cache after rename")

	// Check if the file has been renamed in pendingOps
	opSrc, foundSrc := suite.fileCache.pendingOps.Load(srcFile)
	suite.assert.True(foundSrc, "Src deletion should be in pendingOps after rename")
	suite.assert.True(opSrc.(pendingFlags).isDeletion, "Src pending op should be deletion")

	opDst, foundDst := suite.fileCache.pendingOps.Load(dstFile)
	suite.assert.True(foundDst, "Dst should be in pendingOps after rename")
	suite.assert.False(opDst.(pendingFlags).isDeletion, "Dst pending op should be creation")
}

func (suite *fileCacheTestSuite) TestDeleteScheduledFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	now := time.Now()
	second := (now.Second() + 30) % 60
	cronExpr := fmt.Sprintf("%d * * * * *", second)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "Test"
      cron: %s
      duration: "5s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	// Create file that will be local only (not in cloud) due to scheduler being OFF
	testFile := "delete_test_file.txt"

	handle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: testFile, Mode: 0777},
	)
	suite.assert.NoError(err)

	data := []byte("file to be deleted while in scheduler OFF state")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: data})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Check if the file exists(local and Cloud)
	suite.assert.FileExists(filepath.Join(suite.cache_path, testFile),
		"File should exist in local cache")
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, testFile),
		"File should not exist in cloud storage when scheduler is OFF")

	// Check if file is in pendingOps before deletion
	_, existsInSchedule := suite.fileCache.pendingOps.Load(testFile)
	suite.assert.True(existsInSchedule, "File should be in pendingOps before deletion")

	err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: testFile})
	suite.assert.NoError(err)

	// Check if file has been deleted in local cache
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, testFile),
		"File should not exist in local cache after deletion")

	// Check pendingOps tracks deletion for deferred cloud sync.
	op, existsInScheduleAfterDelete := suite.fileCache.pendingOps.Load(testFile)
	suite.assert.True(existsInScheduleAfterDelete,
		"File should remain in pendingOps after deletion")
	if existsInScheduleAfterDelete {
		suite.assert.True(op.(pendingFlags).isDeletion,
			"Pending op should be marked as deletion after deletion")
	}
}

func (suite *fileCacheTestSuite) TestAddPendingOpSignalsChannel() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "async-signal-file"
	suite.fileCache.addPendingOp(name, pendingFlags{})

	_, exists := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(exists)

	select {
	case <-suite.fileCache.pendingOpAdded:
		// expected signal
	case <-time.After(200 * time.Millisecond):
		suite.Fail("pendingOpAdded should be signaled when adding pending op")
	}
}

func (suite *fileCacheTestSuite) TestUpdateObjectOfflineErrorKeepsPending() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "async-update-offline"
	localPath := filepath.Join(suite.cache_path, name)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("local data"), 0777)
	suite.assert.NoError(err)

	suite.fileCache.addPendingOp(name, pendingFlags{})
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(&common.CloudUnreachableError{})

	err = suite.fileCache.updateObject(name, pendingFlags{})
	suite.assert.Error(err)

	_, stillPending := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(
		stillPending,
		"pending op should remain queued when updateObject fails offline",
	)
}

func (suite *fileCacheTestSuite) TestUpdateObjectDeletionMissingLocalFile() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "async-delete-missing-local"
	suite.fileCache.addPendingOp(name, pendingFlags{isDeletion: true})
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: name}).Return(nil, nil)
	suite.mock.EXPECT().DeleteFile(internal.DeleteFileOptions{Name: name}).Return(nil)

	err := suite.fileCache.updateObject(name, pendingFlags{isDeletion: true})
	suite.assert.NoError(err)

	_, stillPending := suite.fileCache.pendingOps.Load(name)
	suite.assert.False(stillPending, "delete should be synced and removed from pendingOps")
}

func (suite *fileCacheTestSuite) TestUpdateObjectDeletionAlreadyGone() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	fileName := "async-delete-gone-file"
	suite.fileCache.addPendingOp(fileName, pendingFlags{isDeletion: true})
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: fileName}).Return(nil, nil)
	suite.mock.EXPECT().
		DeleteFile(internal.DeleteFileOptions{Name: fileName}).
		Return(syscall.ENOENT)

	dirName := "async-delete-gone-dir"
	suite.fileCache.addPendingOp(dirName, pendingFlags{isDir: true, isDeletion: true})
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: dirName}).Return(nil, nil)
	suite.mock.EXPECT().
		DeleteDir(internal.DeleteDirOptions{Name: dirName}).
		Return(syscall.ENOENT)

	for _, name := range []string{fileName, dirName} {
		flags, _ := suite.fileCache.pendingOps.Load(name)
		err := suite.fileCache.updateObject(name, flags.(pendingFlags))
		suite.assert.NoError(err, name)
		_, stillPending := suite.fileCache.pendingOps.Load(name)
		suite.assert.False(stillPending, "%s: already deleted, so op should clear", name)
	}
}

func (suite *fileCacheTestSuite) TestUpdateObjectCreateDirAlreadyExists() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "async-create-existing-dir"
	err := os.MkdirAll(filepath.Join(suite.cache_path, name), 0777)
	suite.assert.NoError(err)
	suite.fileCache.addPendingOp(name, pendingFlags{isDir: true})
	suite.mock.EXPECT().CreateDir(gomock.Any()).Return(os.ErrExist)

	err = suite.fileCache.updateObject(name, pendingFlags{isDir: true})
	suite.assert.NoError(err)

	_, stillPending := suite.fileCache.pendingOps.Load(name)
	suite.assert.False(stillPending, "existing directory should clear the op")
}

func (suite *fileCacheTestSuite) TestServicePendingOpsOfflineKeepsPending() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "async-service-offline"
	suite.fileCache.addPendingOp(name, pendingFlags{})

	// servicePendingOps should leave queued ops untouched while CloudConnected() is false.
	time.Sleep(1200 * time.Millisecond)
	_, stillPending := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(stillPending)
}

func (suite *fileCacheTestSuite) TestServicePendingOpsProcessesPendingOnline() {
	defer suite.cleanupTest()

	name := "async-service-online"
	localPath := filepath.Join(suite.cache_path, name)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, []byte("async online data"), 0777)
	suite.assert.NoError(err)

	suite.fileCache.addPendingOp(name, pendingFlags{})

	for range 50 {
		_, pending := suite.fileCache.pendingOps.Load(name)
		if !pending {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.False(pending, "pending op should be processed by async uploader when online")
}

func (suite *fileCacheTestSuite) TestRunPendingOpCycleReportsFailure() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	name := "cycle-upload-failure"
	err := os.WriteFile(filepath.Join(suite.cache_path, name), []byte("data"), 0777)
	suite.assert.NoError(err)
	suite.fileCache.addPendingOp(name, pendingFlags{})
	suite.mock.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.ENOSPC)

	_, err = suite.fileCache.runPendingOpCycle()
	suite.assert.ErrorIs(err, syscall.ENOSPC, "failures must be reported so the worker backs off")

	_, pending := suite.fileCache.pendingOps.Load(name)
	suite.assert.True(pending)
}

func (suite *fileCacheTestSuite) TestCreateEmptyFileEqualTrue() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	now := time.Now()
	second := (now.Second() + 30) % 60
	cronExpr := fmt.Sprintf("%d * * * * *", second)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: true
  schedule:
    - name: "Test"
      cron: %s
      duration: "5s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	testFile := "empty_create_test_file.txt"
	handle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: testFile, Mode: 0777},
	)
	suite.assert.NoError(err)

	// Check if file exists in cloud storage immediately (without closing or flushing)
	// When create-empty-file is true, the file should be created in cloud storage immediately
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, testFile),
		"File should exist in cloud storage immediately when create-empty-file is true")

	// Verify the handle is not marked as dirty
	suite.assert.False(
		handle.Dirty(),
		"Handle should not be marked as dirty when create-empty-file is true",
	)

	// The file shouldn't be in pendingOps because it's already in cloud storage
	_, existsInSchedule := suite.fileCache.pendingOps.Load(testFile)
	suite.assert.False(existsInSchedule,
		"File should not be in pendingOps because it's already in cloud storage")

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestReadWriteLocalFile() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	now := time.Now()
	second := (now.Second() + 30) % 60
	cronExpr := fmt.Sprintf("%d * * * * *", second)

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "Test"
      cron: %s
      duration: "5s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		cronExpr,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	testFile := "read_write_local_test.txt"
	initialContent := []byte("initial file content")

	handle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: testFile, Mode: 0777},
	)
	suite.assert.NoError(err)

	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Data: initialContent},
	)
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Check if file is in local cache but not in cloud storage
	suite.assert.FileExists(filepath.Join(suite.cache_path, testFile),
		"File should exist in local cache")
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, testFile),
		"File should not exist in cloud storage when scheduler is OFF")

	// Check if file is in pendingOps initially
	_, existsInSchedule := suite.fileCache.pendingOps.Load(testFile)
	suite.assert.True(existsInSchedule, "File should be in pendingOps after creation")

	// Write to file again with updated content
	newContent := []byte("updated file content")

	handle, err = suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: testFile, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)

	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: newContent})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Check pendingOps to verify changes
	_, stillInSchedule := suite.fileCache.pendingOps.Load(testFile)
	suite.assert.True(stillInSchedule, "File should remain in pendingOps after modification")

	// Verify the local content was updated
	localData, err := os.ReadFile(filepath.Join(suite.cache_path, testFile))
	suite.assert.NoError(err)
	suite.assert.Equal(newContent, localData, "Local file content should be updated")

	// Check if file exists in cloud (should be false)
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, testFile),
		"File should still not exist in cloud storage after modification")
}

func (suite *fileCacheTestSuite) TestInvalidCronExpression() {
	// no file cache is started by this test, so only the default one needs to be stopped
	suite.cleanupTest() // teardown the default file cache generated
	defer os.RemoveAll(suite.cache_path)
	defer os.RemoveAll(suite.fake_storage_path)

	// Set up a configuration with an invalid cron expression
	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "InvalidTest"
      cron: "invalid cron format"
      duration: "5s"
    - name: "ValidTest"
      cron: "0 * * * * *"
      duration: "5s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		suite.fake_storage_path,
	)

	// The invalid schedule should creash the configuration
	suite.assert.Panics(func() { suite.setupTestHelper(configContent) })
}

func (suite *fileCacheTestSuite) TestOverlappingSchedules() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	now := time.Now()
	// Create two schedules that will run in close succession (2 seconds apart)
	// Schedule for 3 seconds in the future to allow setup time
	firstSecond := (now.Second() + 3) % 60
	secondSecond := (now.Second() + 5) % 60

	configContent := fmt.Sprintf(`file_cache:
  path: %s
  offload-io: true
  create-empty-file: false
  schedule:
    - name: "FirstWindow"
      cron: "%d * * * * *"
      duration: "10s"
    - name: "SecondWindow"
      cron: "%d * * * * *"
      duration: "10s"

loopbackfs:
  path: %s`,
		suite.cache_path,
		firstSecond,
		secondSecond,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configContent)

	// Wait for the first upload window to start
	windowStart := now.Truncate(time.Minute).Add(time.Duration(firstSecond) * time.Second)
	if windowStart.Before(now) {
		windowStart = windowStart.Add(time.Minute)
	}
	time.Sleep(time.Until(windowStart) + 100*time.Millisecond)

	file1 := "overlap_test_first_window.txt"
	handle1, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file1, Mode: 0777})
	suite.assert.NoError(err)
	data1 := []byte("file created during first window")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle1, Data: data1})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle1})
	suite.assert.NoError(err)

	// File should be uploaded - poll for up to 6 seconds
	_, err = os.Stat(filepath.Join(suite.fake_storage_path, file1))
	for i := 0; i < 300 && os.IsNotExist(err); i++ {
		time.Sleep(20 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.fake_storage_path, file1))
	}
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file1),
		"File should be uploaded immediately during first window")

	// Create another file to verify we're still in an upload window
	file2 := "overlap_test_second_window.txt"
	handle2, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file2, Mode: 0777})
	suite.assert.NoError(err)
	data2 := []byte("file created during second window")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: handle2, Data: data2})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle2})
	suite.assert.NoError(err)

	// Poll for second file upload
	_, err = os.Stat(filepath.Join(suite.fake_storage_path, file2))
	for i := 0; i < 300 && os.IsNotExist(err); i++ {
		time.Sleep(20 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.fake_storage_path, file2))
	}
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, file2),
		"File should be uploaded immediately during second window")

	// Modify the first file and verify it still uploads immediately
	handle1, err = suite.fileCache.OpenFile(internal.OpenFileOptions{
		Name:  file1,
		Flags: os.O_RDWR,
		Mode:  0777,
	})
	suite.assert.NoError(err)
	updatedData := []byte(" - updated in second window")
	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle1,
		Data:   updatedData,
		Offset: int64(len(data1)),
	})
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle1})
	suite.assert.NoError(err)

	// Verify updated data was uploaded - poll for the update
	expectedData := append(data1, updatedData...)
	var cloudData []byte
	for range 300 {
		cloudData, err = os.ReadFile(filepath.Join(suite.fake_storage_path, file1))
		if err == nil && len(cloudData) == len(expectedData) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	suite.assert.NoError(err)
	suite.assert.Equal(expectedData, cloudData,
		"File should be updated immediately in the second window")
}

// setupMockFileCacheForFlush creates a file cache backed by a gomock NextComponent
// and returns (fileCache, mockComponent, cachePath, cleanup).
// The caller must defer cleanup() to stop the independent file cache and remove its temp dir.
// The suite-level loopback and fileCache are left running throughout and are not affected.
func (suite *fileCacheTestSuite) setupMockFileCacheForFlush(
	mockCtrl *gomock.Controller,
) (*FileCache, *internal.MockComponent, string, func()) {
	mockComponent := internal.NewMockComponent(mockCtrl)

	randStr := randomString(8)
	cachePath := filepath.Join(home_dir, "file_cache"+randStr)
	cfg := fmt.Sprintf("file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 0", cachePath)

	// Overwrite global config to configure the independent FileCache, then immediately
	// restore the original config so the suite-level components are unaffected.
	err := config.ReadConfigFromReader(strings.NewReader(cfg))
	suite.assert.NoError(err)

	fcComp := NewFileCacheComponent()
	fcComp.SetNextComponent(mockComponent)
	err = fcComp.Configure(true)
	suite.assert.NoError(err)

	// Restore the suite's original config so subsequent suite-level operations work correctly.
	err = config.ReadConfigFromReader(strings.NewReader(suite.configString))
	suite.assert.NoError(err)

	mockComponent.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	mockComponent.EXPECT().Stop().Return(nil).Times(1)
	mockComponent.EXPECT().CloudConnected().Return(true).AnyTimes()

	err = mockComponent.Start(context.Background())
	suite.assert.NoError(err)
	err = fcComp.Start(context.Background())
	suite.assert.NoError(err)

	fc := fcComp.(*FileCache)

	cleanup := func() {
		_ = fc.Stop()
		_ = mockComponent.Stop()
		os.RemoveAll(cachePath)
	}

	return fc, mockComponent, cachePath, cleanup
}

// TestFlushFileConcurrent verifies that concurrent FlushFile calls for the same file
// are serialized by the per-file lock.
//
// The mock NextComponent's CopyFromFile tracks the number of concurrent in-flight
// uploads via an atomic counter and sleeps briefly to widen the race window.
// If two uploads ever overlap (counter > 1), the mock returns an error that mimics
// the Azure Storage InvalidBlockList failure.
// With the per-file lock this can never happen; without it, the overlapping calls
// would cause the test to fail.
func (suite *fileCacheTestSuite) TestFlushFileConcurrent() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	// Create a real local file in the cache (createEmptyFile=false means no NextComponent call).
	path := "concurrent_flush.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("concurrent flush test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	fc.fileLocks.Get(path).Inc() // simulate an open handle

	// Track concurrent in-flight CopyFromFile calls.
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	// The mock CopyFromFile blocks briefly so that without serialization,
	// multiple goroutines would be inside it at the same time.
	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			// Record the high-water mark of concurrent callers.
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}

			// Hold the "upload" open long enough for other goroutines to arrive.
			time.Sleep(50 * time.Millisecond)

			inFlight.Add(-1)

			if cur > 1 {
				// This is what Azure Storage would return when two PutBlockList calls race.
				return fmt.Errorf(
					"InvalidBlockList: concurrent upload detected (%d in-flight)",
					cur,
				)
			}
			return nil
		}).
		AnyTimes()

	// Launch concurrent flushes (simulating multiple libfuse_flush calls from dup'd fds).
	concurrency := 5
	var wg sync.WaitGroup
	errs := make([]error, concurrency)
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func(idx int) {
			defer wg.Done()
			// Re-dirty the handle before each flush so that the fast-path dirty check
			// doesn't skip the upload. In the real world each fd's close sets dirty via
			// libfuse_flush (fileHandle.dirty != 0).
			handle.Flags.Set(handlemap.HandleFlagDirty)
			errs[idx] = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		suite.assert.NoError(e, "FlushFile goroutine %d returned error: %v", i, e)
	}

	// The per-file lock must have serialized all uploads; at no point should more
	// than one CopyFromFile have been in-flight simultaneously.
	suite.assert.EqualValues(
		1,
		maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized",
		maxInFlight.Load(),
	)

	f.Close()
}

// TestFlushFileConcurrentWithRelease verifies that a concurrent FlushFile call
// (from libfuse_flush) and ReleaseFile (close) are properly serialized so that
// CopyFromFile never runs in parallel.
func (suite *fileCacheTestSuite) TestFlushFileConcurrentWithRelease() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	path := "concurrent_flush_release.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("concurrent flush release test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	fc.fileLocks.Get(path).Inc() // simulate an open handle

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			if cur > 1 {
				return fmt.Errorf(
					"InvalidBlockList: concurrent upload detected (%d in-flight)",
					cur,
				)
			}
			return nil
		}).
		AnyTimes()

	// Start a concurrent flush to simulate libfuse_flush from a dup'd fd.
	var wg sync.WaitGroup
	var flushErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		flushErr = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()

	// ReleaseFile on the same handle races with the flush above.
	// releaseFileInternal calls FlushFile internally, so both paths compete.
	releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})

	wg.Wait()
	suite.assert.NoError(flushErr, "concurrent FlushFile should not fail")
	suite.assert.NoError(releaseErr, "ReleaseFile should not fail")
	suite.assert.EqualValues(
		1,
		maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized",
		maxInFlight.Load(),
	)
}

// TestFlushFileSyncFileConcurrent verifies that SyncFile (which calls FlushFile internally)
// and a direct FlushFile call are serialized so that CopyFromFile never runs concurrently.
func (suite *fileCacheTestSuite) TestFlushFileSyncFileConcurrent() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, cachePath, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	path := "sync_flush_concurrent.txt"
	localPath := filepath.Join(cachePath, path)
	err := os.MkdirAll(filepath.Dir(localPath), 0755)
	suite.assert.NoError(err)
	f, err := os.Create(localPath)
	suite.assert.NoError(err)
	_, err = f.WriteString("sync flush concurrent test data")
	suite.assert.NoError(err)

	handle := handlemap.NewHandle(path)
	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	handle.Flags.Set(handlemap.HandleFlagDirty)
	fc.fileLocks.Get(path).Inc() // simulate an open handle

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			if cur > 1 {
				return fmt.Errorf(
					"InvalidBlockList: concurrent upload detected (%d in-flight)",
					cur,
				)
			}
			return nil
		}).
		AnyTimes()

	// Launch concurrent SyncFile (calls FlushFile internally) and direct FlushFile.
	var wg sync.WaitGroup
	var syncErr, flushErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		syncErr = fc.SyncFile(internal.SyncFileOptions{Handle: handle})
	}()
	go func() {
		defer wg.Done()
		flushErr = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()
	wg.Wait()

	suite.assert.NoError(syncErr, "SyncFile should not fail")
	suite.assert.NoError(flushErr, "FlushFile should not fail")
	suite.assert.EqualValues(
		1,
		maxInFlight.Load(),
		"expected max 1 concurrent CopyFromFile, got %d — uploads were not serialized",
		maxInFlight.Load(),
	)

	f.Close()
}

// expectBlockingUploads makes the mock CopyFromFile read the file it is asked to upload and report that snapshot.
// The first upload then waits for finishFirstUpload to be closed, so the test can act while it is in progress.
func expectBlockingUploads(
	mockComponent *internal.MockComponent,
	times int,
) (snapshots chan []byte, finishFirstUpload chan struct{}) {
	snapshots = make(chan []byte, times)
	finishFirstUpload = make(chan struct{})
	uploads := 0
	mockComponent.EXPECT().
		CopyFromFile(gomock.Any()).
		DoAndReturn(func(opts internal.CopyFromFileOptions) error {
			data, err := io.ReadAll(opts.File)
			if err != nil {
				return err
			}
			snapshots <- data
			// Uploads of a file are serialized by FlushFile, so this counter needs no locking.
			uploads++
			if uploads == 1 {
				<-finishFirstUpload
			}
			return nil
		}).
		Times(times)
	return snapshots, finishFirstUpload
}

// createFileForFlush creates a file through the file cache, with default permissions so no chmod is replayed on upload
func (suite *fileCacheTestSuite) createFileForFlush(fc *FileCache, name string) *handlemap.Handle {
	handle, err := fc.CreateFile(
		internal.CreateFileOptions{Name: name, Mode: common.DefaultFilePermissionBits},
	)
	suite.Require().NoError(err)
	return handle
}

// flushAsync runs FlushFile in the background. The result is delivered even if FlushFile does not return normally
// (e.g. on an unexpected mock call), so that the test fails instead of hanging.
func flushAsync(fc *FileCache, handle *handlemap.Handle) <-chan error {
	done := make(chan error, 1)
	go func() {
		err := fmt.Errorf("FlushFile of %s did not return", handle.Path)
		defer func() { done <- err }()
		err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	}()
	return done
}

// nextUpload waits for the next upload to read the file and returns the data it read
func (suite *fileCacheTestSuite) nextUpload(snapshots chan []byte) []byte {
	select {
	case data := <-snapshots:
		return data
	case <-time.After(30 * time.Second):
		suite.FailNow("timed out waiting for the file to be uploaded")
		return nil
	}
}

// assertUploaded checks the content sent to storage by the next upload, which must have happened already.
func (suite *fileCacheTestSuite) assertUploaded(snapshots chan []byte, want []byte) {
	select {
	case got := <-snapshots:
		suite.assert.Equal(want, got)
	default:
		suite.Fail("file was not uploaded again, storage keeps a stale copy")
	}
}

// TestFlushFileWriteDuringUpload: a flush (e.g. a forked child closing its copy of the fd) uploads a snapshot of the
// file while the application keeps writing through the same handle. The flush on close must upload those writes too,
// instead of finding the handle clean and leaving the stale snapshot in storage (issue #2348).
func (suite *fileCacheTestSuite) TestFlushFileWriteDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "write_during_upload.mp3")
	defer handle.GetFileObject().Close()

	first, second := []byte("first half,"), []byte("second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: first})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(first, suite.nextUpload(snapshots))

	// The application writes the rest of the file while the snapshot is uploaded, then closes the file.
	_, err = fc.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: int64(len(first)), Data: second},
	)
	suite.assert.NoError(err)
	finalFlush := flushAsync(fc, handle)

	// Give the final flush time to queue up behind the upload in progress.
	time.Sleep(50 * time.Millisecond)
	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.NoError(<-finalFlush)

	suite.assertUploaded(snapshots, append(first, second...))
	suite.assert.False(handle.Dirty())
}

// TestReleaseFileAfterWriteDuringUpload: same as above, but the file is closed only after the earlier upload completed.
// The writes that landed during that upload must keep the handle dirty, so that release uploads them.
func (suite *fileCacheTestSuite) TestReleaseFileAfterWriteDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "release_after_write_during_upload.mp3")

	first, second := []byte("first half,"), []byte("second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: first})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(first, suite.nextUpload(snapshots))

	_, err = fc.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: int64(len(first)), Data: second},
	)
	suite.assert.NoError(err)

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.True(handle.Dirty(), "write made during the upload must keep the handle dirty")

	err = fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assertUploaded(snapshots, append(first, second...))
	suite.assert.False(handle.Dirty())
}

// TestFlushFileTruncateDuringUpload: same as TestFlushFileWriteDuringUpload, but the application truncates the file
// through its open handle (ftruncate) while the snapshot is uploaded. The truncation must reach storage as well.
func (suite *fileCacheTestSuite) TestFlushFileTruncateDuringUpload() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "truncate_during_upload.mp3")
	defer handle.GetFileObject().Close()

	data := []byte("first half,second half")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 2)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(data, suite.nextUpload(snapshots))

	err = fc.TruncateFile(
		internal.TruncateFileOptions{Handle: handle, Name: handle.Path, OldSize: -1, NewSize: 10},
	)
	suite.assert.NoError(err)

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.True(
		handle.Dirty(),
		"truncation made during the upload must keep the handle dirty",
	)

	err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assertUploaded(snapshots, data[:10])
	suite.assert.False(handle.Dirty())
}

// TestFlushFileWaitsForUploadInProgress: a flush with nothing new to upload must not return while another flush of
// the same handle is still uploading, so that close() only succeeds once the data is in storage. It must not upload
// the file again either.
func (suite *fileCacheTestSuite) TestFlushFileWaitsForUploadInProgress() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "flush_waits_for_upload.mp3")
	defer handle.GetFileObject().Close()

	data := []byte("complete file")
	_, err := fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data})
	suite.assert.NoError(err)

	snapshots, finishFirstUpload := expectBlockingUploads(mockComponent, 1)
	firstFlush := flushAsync(fc, handle)
	suite.assert.Equal(data, suite.nextUpload(snapshots))
	suite.assert.True(handle.Dirty(), "handle must not look clean while its data is being uploaded")

	secondFlush := flushAsync(fc, handle)
	select {
	case err := <-secondFlush:
		suite.Fail(
			"flush returned while the upload of the file was still in progress",
			"err: %v",
			err,
		)
	case <-time.After(100 * time.Millisecond):
	}

	close(finishFirstUpload)
	suite.assert.NoError(<-firstFlush)
	suite.assert.NoError(<-secondFlush)
	suite.assert.False(handle.Dirty())
}

// TestFlushFileUploadFailureKeepsDirty: a failed upload must leave the handle dirty, so the next flush retries it.
func (suite *fileCacheTestSuite) TestFlushFileUploadFailureKeepsDirty() {
	defer suite.cleanupTest()
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	fc, mockComponent, _, cleanup := suite.setupMockFileCacheForFlush(mockCtrl)
	defer cleanup()

	handle := suite.createFileForFlush(fc, "flush_upload_failure.mp3")
	defer handle.GetFileObject().Close()

	gomock.InOrder(
		mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(syscall.EIO),
		mockComponent.EXPECT().CopyFromFile(gomock.Any()).Return(nil),
	)

	err := fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.Equal(syscall.EIO, err)
	suite.assert.True(handle.Dirty())
	suite.assert.False(handle.Flags.IsSet(handlemap.HandleFlagFlushing))

	err = fc.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
}

func (suite *fileCacheTestSuite) TestGetAttrCase1() {
	defer suite.cleanupTest()
	// Setup
	file := "file24"
	// Create files directly in "fake_storage"
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
}

func (suite *fileCacheTestSuite) TestGetAttrCase2() {
	defer suite.cleanupTest()
	// Setup
	file := "file25"
	// By default createEmptyFile is false, so we will not create these files in cloud storage until they are closed.
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
}

func (suite *fileCacheTestSuite) TestGetAttrCase3() {
	defer suite.cleanupTest()
	// Setup
	file := "file26"
	// By default createEmptyFile is false, so we will not create these files in cloud storage until they are closed.
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: file, NewSize: 1024})
	suite.assert.NoError(err)
	// Create the files in fake_storage and simulate different sizes
	//suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777}) // Length is default 0

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(1024, attr.Size)
}

func (suite *fileCacheTestSuite) TestGetAttrDirtyOpenHandle() {
	defer suite.cleanupTest()

	file := "file26_dirty"

	// Create file in cloud storage so GetAttr has a baseline there.
	handle, err := suite.loopback.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	err = suite.loopback.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Open via file cache and write without flushing, leaving a dirty handle.
	openHandle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: file, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	handlemap.Add(openHandle)

	data := []byte("dirty data")
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: openHandle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)

	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(len(data), attr.Size)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: openHandle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestGetAttrLocalOverlayRequiresCachePolicy() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	file := "overlay-file"
	localPath := filepath.Join(suite.cache_path, file)
	err := os.WriteFile(localPath, []byte("local data"), 0777)
	suite.assert.NoError(err)
	cloudAttr := &internal.ObjAttr{Path: file, Name: file, Size: 3, Mtime: time.Now()}
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: file}).
		Return(cloudAttr, nil).
		Times(2)

	// a stray local file the cache policy does not track would be re-downloaded, so cloud wins
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.EqualValues(3, attr.Size)

	// a tracked local file overrides the cloud size and mtime
	suite.fileCache.policy.CacheValid(localPath)
	attr, err = suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.EqualValues(len("local data"), attr.Size)
	suite.assert.EqualValues(3, cloudAttr.Size, "cloud attributes must not be modified")
}

func (suite *fileCacheTestSuite) TestGetAttrDirectoryIgnoresLocalCopy() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	dir := "overlay-dir"
	err := os.Mkdir(filepath.Join(suite.cache_path, dir), 0777)
	suite.assert.NoError(err)
	cloudAttr := internal.CreateObjAttrDir(dir)
	suite.mock.EXPECT().GetAttr(internal.GetAttrOptions{Name: dir}).Return(cloudAttr, nil)

	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: dir})
	suite.assert.NoError(err)
	suite.assert.Same(cloudAttr, attr)
}

func (suite *fileCacheTestSuite) TestGetAttrCase4() {
	defer suite.cleanupTest()

	suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)

	// Setup
	file := "file27"
	// By default createEmptyFile is false, so we will not create these files in cloud storage until they are closed.
	createHandle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: file, Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(createHandle)

	size := (100 * 1024 * 1024)
	data := make([]byte, size)

	written, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: createHandle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(size, written)

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Wait  file is evicted
	time.Sleep(minimumFileCacheTimeout * time.Second)
	_, err = os.Stat(filepath.Join(suite.cache_path, file))
	for i := 0; i < 20*minimumFileCacheTimeout && !os.IsNotExist(err); i++ {
		time.Sleep(100 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.cache_path, file))
	}
	suite.assert.True(os.IsNotExist(err))

	// open the file in parallel and try getting the size of file while open is on going
	errCh := make(chan error, 1)
	go func() {
		openHandle, openErr := suite.fileCache.OpenFile(
			internal.OpenFileOptions{Name: file, Mode: 0666},
		)
		if openErr == nil && openHandle != nil {
			openErr = suite.fileCache.ReleaseFile(
				internal.ReleaseFileOptions{Handle: openHandle},
			)
		}
		errCh <- openErr
	}()

	// Read the Directory
	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(size, attr.Size)

	openErr := <-errCh
	suite.assert.NoError(openErr)
}

func (suite *fileCacheTestSuite) TestGetAttrOfflineCachedMetadata() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	file := "offline-getattr-metadata"
	attrs := &internal.ObjAttr{Path: file, Name: "offline-getattr-metadata", Size: 11}
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: file}).
		Return(attrs, &common.CloudUnreachableError{})

	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(11, attr.Size)
}

func (suite *fileCacheTestSuite) TestGetAttrOfflineLocalFallback() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	file := "offline-getattr-local"
	localData := []byte("local cached data")
	localPath := filepath.Join(suite.cache_path, file)
	err := os.MkdirAll(filepath.Dir(localPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(localPath, localData, 0777)
	suite.assert.NoError(err)

	offlineNoCacheErr := &common.NoCachedDataError{
		Message:    "no cached metadata",
		CacheError: &common.CloudUnreachableError{},
	}
	suite.mock.EXPECT().
		GetAttr(internal.GetAttrOptions{Name: file}).
		Return(nil, offlineNoCacheErr).
		Times(2)

	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: file})
	suite.assert.NoError(err)
	suite.assert.NotNil(attr)
	suite.assert.Equal(file, attr.Path)
	suite.assert.EqualValues(len(localData), attr.Size)
}

// func (suite *fileCacheTestSuite) TestGetAttrError() {
// defer suite.cleanupTest()
// 	// Setup
// 	name := "file"
// 	attr, err := suite.fileCache.GetAttr(internal.GetAttrOptions{Name: name})
// 	suite.assert.NotNil(err)
// 	suite.assert.EqualValues(syscall.ENOENT, err)
// 	suite.assert.EqualValues("", attr.Name)
// }

func (suite *fileCacheTestSuite) TestRenameFileNotInCache() {
	defer suite.cleanupTest()
	// Setup
	src := "source1"
	dst := "destination1"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, src))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, src)) // Src does not exist
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, dst))   // Dst does exist
}

func (suite *fileCacheTestSuite) TestRenameFileOfflineCachedSrc() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	src := "offline-rename-src"
	dst := "offline-rename-dst"
	srcLocalPath := filepath.Join(suite.cache_path, src)
	err := os.MkdirAll(filepath.Dir(srcLocalPath), 0777)
	suite.assert.NoError(err)
	err = os.WriteFile(srcLocalPath, []byte("cached data"), 0777)
	suite.assert.NoError(err)

	suite.mock.EXPECT().
		RenameFile(internal.RenameFileOptions{Src: src, Dst: dst}).
		Return(&common.CloudUnreachableError{})

	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, dst))

	opSrc, srcFound := suite.fileCache.pendingOps.Load(src)
	suite.assert.True(srcFound, "Src deletion should be in pendingOps after offline rename")
	suite.assert.True(opSrc.(pendingFlags).isDeletion)

	opDst, dstFound := suite.fileCache.pendingOps.Load(dst)
	suite.assert.True(dstFound, "Dst creation should be in pendingOps after offline rename")
	suite.assert.False(opDst.(pendingFlags).isDeletion)
}

func (suite *fileCacheTestSuite) TestRenameFileOfflineMissingSrc() {
	// enable mock component
	suite.cleanupTest()
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true",
		suite.cache_path,
	)
	suite.useMock = true
	suite.setupTestHelper(defaultConfig)
	defer suite.cleanupTest()

	src := "offline-rename-missing-src"
	dst := "offline-rename-missing-dst"
	suite.mock.EXPECT().
		RenameFile(internal.RenameFileOptions{Src: src, Dst: dst}).
		Return(&common.CloudUnreachableError{})

	err := suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.Error(err)
	suite.assert.ErrorIs(err, &common.CloudUnreachableError{})

	_, dstFound := suite.fileCache.pendingOps.Load(dst)
	suite.assert.False(dstFound, "Dst should not be queued when offline rename fails")
}

func (suite *fileCacheTestSuite) TestRenameFileInCache() {
	defer suite.cleanupTest()
	// Setup
	src := "source2"
	dst := "destination2"
	createHandle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: src, Mode: 0666},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Path should be in the file cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, src))
	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, src))

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, src)) // Src does not exist
	suite.assert.FileExists(
		filepath.Join(suite.cache_path, dst),
	) // Dst shall exists in cache
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, src)) // Src does not exist
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, dst))   // Dst does exist
}

// TestValidateObjectName exercises the containment guard directly, covering
// names that stay within the cache root, names that escape it, and names
// containing a backslash.
func (suite *fileCacheTestSuite) TestValidateObjectName() {
	defer suite.cleanupTest()

	// Names that stay within the cache root must be accepted.
	validNames := []string{
		"",
		"file",
		"dir/file",
		"a/b/c/file.txt",
		"a/./b",
		"a..b",
		"..file",
	}
	for _, name := range validNames {
		suite.assert.NoError(
			suite.fileCache.validateObjectName(name),
			"expected %q to be valid",
			name,
		)
	}

	// Names that escape or leave and re-enter the cache root are invalid. So are names with a
	// backslash, which some cloud storage (e.g. Azure Storage) treats as '/'.
	invalidNames := []string{
		"..",
		"../file",
		"../../etc/crontab",
		"a/../../escape",
		"a/b/../../../escape",
		"../" + filepath.Base(suite.cache_path) + "/file",
		"/etc/crontab",
		`../dir\file`,
		`..\..\etc\crontab`,
		`dir\file`,
	}
	for _, name := range invalidNames {
		suite.assert.Equal(
			syscall.EINVAL,
			suite.fileCache.validateObjectName(name),
			"expected %q to be rejected",
			name,
		)
	}
}

// TestRenameFilePathTraversal verifies that a rename cannot overwrite a file
// outside the cache, whether the destination uses "/" or "\" separators.
func (suite *fileCacheTestSuite) TestRenameFilePathTraversal() {
	defer suite.cleanupTest()

	// Create a canary file outside the cache root that must not be overwritten.
	victim := filepath.Join(home_dir, "file_cache_victim_"+randomString(6))
	err := os.WriteFile(victim, []byte("original"), 0644)
	suite.assert.NoError(err)
	defer os.Remove(victim)

	src := "payload"
	createHandle, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: src, Mode: 0666},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Build a destination that escapes the cache root and lands on the victim.
	rel, err := filepath.Rel(suite.cache_path, victim)
	suite.assert.NoError(err)
	rel = filepath.ToSlash(rel)
	suite.assert.True(strings.HasPrefix(rel, ".."))

	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: rel})
	suite.assert.Error(err)
	suite.assert.Equal(syscall.EINVAL, err)

	// Backslash names are rejected, so they never reach cloud storage or the local cache.
	backslash := `..\` + filepath.Base(victim)
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: backslash})
	suite.assert.Equal(syscall.EINVAL, err)
	if runtime.GOOS != "windows" {
		// On Windows, "\" is a path separator so joining fake_storage_path with
		// "..\<victim>" resolves to the existing victim file itself.
		_, err = os.Stat(filepath.Join(suite.fake_storage_path, backslash))
		suite.assert.True(os.IsNotExist(err))
	}

	// The victim file must remain untouched.
	data, err := os.ReadFile(victim)
	suite.assert.NoError(err)
	suite.assert.Equal("original", string(data))
}

// TestFileCachePathTraversalRejected verifies that all name-taking file-cache
// operations reject paths that escape the cache root, covering ".." traversal
// and absolute-path results.
func (suite *fileCacheTestSuite) TestFileCachePathTraversalRejected() {
	defer suite.cleanupTest()

	escapingNames := []string{
		"../escape",
		"../../etc/crontab",
		"a/../../escape",
		"../" + filepath.Base(suite.cache_path) + "/file",
		"/absolute",
		`../dir\file`,
	}

	for _, name := range escapingNames {
		_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "CreateFile should reject %s", name)

		_, err = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "OpenFile should reject %s", name)

		err = suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "DeleteFile should reject %s", name)

		err = suite.fileCache.DeleteDir(internal.DeleteDirOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "DeleteDir should reject %s", name)

		err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: name, NewSize: 0})
		suite.assert.Equal(syscall.EINVAL, err, "TruncateFile should reject %s", name)

		err = suite.fileCache.Chmod(internal.ChmodOptions{Name: name, Mode: 0666})
		suite.assert.Equal(syscall.EINVAL, err, "Chmod should reject %s", name)

		err = suite.fileCache.Chown(internal.ChownOptions{Name: name, Owner: 0, Group: 0})
		suite.assert.Equal(syscall.EINVAL, err, "Chown should reject %s", name)

		_, err = suite.fileCache.GetAttr(internal.GetAttrOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "GetAttr should reject %s", name)

		err = suite.fileCache.CreateDir(internal.CreateDirOptions{Name: name, Mode: 0777})
		suite.assert.Equal(syscall.EINVAL, err, "CreateDir should reject %s", name)

		_, _, err = suite.fileCache.StreamDir(internal.StreamDirOptions{Name: name})
		suite.assert.Equal(syscall.EINVAL, err, "StreamDir should reject %s", name)

		suite.assert.False(suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: name}),
			"IsDirEmpty should report not empty for %s", name)

		err = suite.fileCache.FileUsed(name)
		suite.assert.Equal(syscall.EINVAL, err, "FileUsed should reject %s", name)

		err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: name, Dst: "safe"})
		suite.assert.Equal(syscall.EINVAL, err, "RenameFile should reject src %s", name)

		err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: "safe", Dst: name})
		suite.assert.Equal(syscall.EINVAL, err, "RenameFile should reject dst %s", name)

		err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: name, Dst: "safe"})
		suite.assert.Equal(syscall.EINVAL, err, "RenameDir should reject src %s", name)

		err = suite.fileCache.RenameDir(internal.RenameDirOptions{Src: "safe", Dst: name})
		suite.assert.Equal(syscall.EINVAL, err, "RenameDir should reject dst %s", name)
	}
}

func (suite *fileCacheTestSuite) TestRenameFileAndCacheCleanup() {
	defer suite.cleanupTest()

	suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)

	src := "source4"
	dst := "destination4"
	createHandle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Path should be in the file cache
	suite.assert.FileExists(suite.cache_path + "/" + src)
	// Path should be in fake storage
	suite.assert.FileExists(suite.fake_storage_path + "/" + src)

	// RenameFile
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{Src: src, Dst: dst})
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	suite.assert.False(suite.fileCache.policy.IsCached(filepath.Join(suite.cache_path, src)))
	suite.assert.NoFileExists(suite.cache_path + "/" + src)        // Src does not exist
	suite.assert.FileExists(suite.cache_path + "/" + dst)          // Dst shall exists in cache
	suite.assert.NoFileExists(suite.fake_storage_path + "/" + src) // Src does not exist
	suite.assert.FileExists(suite.fake_storage_path + "/" + dst)   // Dst does exist

	suite.assert.FileExists(suite.cache_path + "/" + dst) // Dst shall exists in cache

	// Wait for the cache cleanup to occur
	time.Sleep(minimumFileCacheTimeout * time.Second)
	_, err = os.Stat(filepath.Join(suite.cache_path, dst))
	for i := 0; i < 20*minimumFileCacheTimeout && !os.IsNotExist(err); i++ {
		time.Sleep(100 * time.Millisecond)
		_, err = os.Stat(filepath.Join(suite.cache_path, dst))
	}
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, dst)) // Dst shall not exists in cache
}

func (suite *fileCacheTestSuite) TestRenameOpenFileCase1() {
	defer suite.cleanupTest()

	src := "source5"
	dst := "destination5"

	// create file in cloud
	createHandle, _ := suite.loopback.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// open file for writing
	handle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{Name: src, Flags: os.O_RDWR, Mode: 0777},
	)
	suite.assert.NoError(err)
	handlemap.Add(handle)
	// Path should not be in the file cache (lazy open)
	suite.assert.NoFileExists(suite.cache_path + "/" + src)

	// rename open file
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{
		Src: src,
		Dst: dst,
	})
	suite.assert.NoError(err)
	// rename succeeded in cloud
	suite.assert.NoFileExists(filepath.Join(suite.fake_storage_path, src))
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, dst))
	// still in lazy open state
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, src))
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, dst))

	// write to file handle
	data := []byte("newdata")
	n, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle,
		Data:   data,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)
	// open is completed (file is downloaded), and writes go to the correct file
	suite.assert.NoFileExists(filepath.Join(suite.cache_path, src))
	suite.assert.FileExists(filepath.Join(suite.cache_path, dst))

	// Close file handle
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle,
	})
	suite.assert.NoError(err)

	// Check cloud storage
	suite.assert.NoFileExists(path.Join(suite.fake_storage_path, src)) // Src does not exist
	suite.assert.FileExists(path.Join(suite.fake_storage_path, dst))   // Dst does exist
	dstData, err := os.ReadFile(path.Join(suite.fake_storage_path, dst))
	suite.assert.NoError(err)
	suite.assert.Equal(data, dstData)
}

func (suite *fileCacheTestSuite) TestRenameOpenFileCase2() {
	defer suite.cleanupTest()

	src := "source6"
	dst := "destination6"

	// create source file
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	suite.assert.NoError(err)
	handlemap.Add(handle)
	// Path should be in the file cache
	suite.assert.FileExists(suite.cache_path + "/" + src)

	// rename open file
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{
		Src: src,
		Dst: dst,
	})
	suite.assert.NoError(err)

	// write to file handle
	data := []byte("newdata")
	n, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle,
		Data:   data,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(data), n)

	// Close file handle
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle,
	})
	suite.assert.NoError(err)

	// Check cloud storage
	suite.assert.NoFileExists(path.Join(suite.fake_storage_path, src)) // Src does not exist
	suite.assert.FileExists(path.Join(suite.fake_storage_path, dst))   // Dst does exist
	dstData, err := os.ReadFile(path.Join(suite.fake_storage_path, dst))
	suite.assert.NoError(err)
	suite.assert.Equal(data, dstData)
}

func (suite *fileCacheTestSuite) TestRenameOpenFileCase3() {
	defer suite.cleanupTest()

	// Setup
	src := "source7"
	dst := "destination7"
	// create source file
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0666})
	suite.assert.NoError(err)
	handlemap.Add(handle)
	// Path should be in the file cache
	suite.assert.FileExists(suite.cache_path + "/" + src)
	// write to file handle
	initialData := []byte("initialData")
	n, err := suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle,
		Data:   initialData,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(initialData), n)
	// flush to cloud
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{
		Handle: handle,
	})
	suite.assert.NoError(err)
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, src))

	// rename open file
	err = suite.fileCache.RenameFile(internal.RenameFileOptions{
		Src: src,
		Dst: dst,
	})
	suite.assert.NoError(err)
	// write to file handle
	newData := []byte("newData")
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle,
		Data:   newData,
		Offset: int64(len(initialData)),
	})
	suite.assert.NoError(err)
	suite.assert.Equal(len(newData), n)
	// Close file handle
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{
		Handle: handle,
	})
	suite.assert.NoError(err)

	// Check that cloud storage got all data and file was renamed properly
	suite.assert.NoFileExists(path.Join(suite.fake_storage_path, src)) // Src does not exist
	suite.assert.FileExists(path.Join(suite.fake_storage_path, dst))   // Dst does exist
	dstData, err := os.ReadFile(path.Join(suite.fake_storage_path, dst))
	suite.assert.NoError(err)
	suite.assert.Equal(append(initialData, newData...), dstData)
}

// TestLateFsyncedReleaseKeepsReusedFile covers the kernel delivering a release after the application has
// renamed the fsynced file and created a new file with the same name.
func (suite *fileCacheTestSuite) TestLateFsyncedReleaseKeepsReusedFile() {
	defer suite.cleanupTest()
	fc := suite.fileCache
	tmp, final := "file_temp", "file"

	h0, err := fc.CreateFile(internal.CreateFileOptions{Name: tmp, Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h0, Data: []byte("round 1")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.SyncFile(internal.SyncFileOptions{Handle: h0}))
	suite.Require().NoError(fc.FlushFile(internal.FlushFileOptions{Handle: h0}))
	suite.Require().NoError(fc.RenameFile(internal.RenameFileOptions{Src: tmp, Dst: final}))

	h1, err := fc.CreateFile(internal.CreateFileOptions{Name: tmp, Mode: 0644})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: h1, Data: []byte("round 2")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h0}))
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h1}))

	for name, want := range map[string]string{final: "round 1", tmp: "round 2"} {
		data, err := os.ReadFile(filepath.Join(suite.fake_storage_path, name))
		suite.NoError(err)
		suite.Equal(want, string(data), name)
	}
}

func (suite *fileCacheTestSuite) TestConcurrentCloseRenamePurge() {
	defer suite.cleanupTest()
	// use the shortest cache timeout, so the stable file is evicted once all its handles are closed
	suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)

	fc := suite.fileCache
	const closeCount = 1050
	const renameWorkers = 8
	const renameRounds = 12
	const openWorkers = 12

	stable := "stable"
	handle, err := fc.CreateFile(internal.CreateFileOptions{Name: stable, Mode: 0600})
	suite.Require().NoError(err)
	_, err = fc.WriteFile(&internal.WriteFileOptions{Handle: handle, Data: []byte("stable")})
	suite.Require().NoError(err)
	suite.Require().NoError(fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle}))

	handles := make([]*handlemap.Handle, closeCount)
	for i := range handles {
		handles[i], err = fc.OpenFile(
			internal.OpenFileOptions{Name: stable, Flags: os.O_RDONLY, Mode: 0600},
		)
		suite.Require().NoError(err)
	}

	// Purge many files first, so cleanup is busy when the burst of closes and renames starts.
	for i := 0; i < 1000; i++ {
		fc.policy.CachePurge(filepath.Join(suite.cache_path, fmt.Sprintf("unused-%d", i)))
	}

	start := make(chan struct{})
	errs := make(chan error, closeCount+renameWorkers+openWorkers)
	var wg sync.WaitGroup
	run := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := fn(); err != nil {
				errs <- err
			}
		}()
	}

	for _, h := range handles {
		h := h
		run(func() error {
			return fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
		})
	}

	for worker := 0; worker < renameWorkers; worker++ {
		src := fmt.Sprintf("file_temp_%d", worker)
		dst := fmt.Sprintf("file_%d", worker)
		run(func() error {
			for round := 0; round < renameRounds; round++ {
				data := []byte(fmt.Sprintf("small file %d/%d", worker, round))
				h, err := fc.CreateFile(internal.CreateFileOptions{Name: src, Mode: 0600})
				if err != nil {
					return fmt.Errorf("create %s: %w", src, err)
				}
				if _, err := fc.WriteFile(
					&internal.WriteFileOptions{Handle: h, Data: data},
				); err != nil {
					return fmt.Errorf("write %s: %w", src, err)
				}
				if err := fc.FlushFile(internal.FlushFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("flush %s: %w", src, err)
				}
				if err := fc.SyncFile(internal.SyncFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("sync %s: %w", src, err)
				}
				if err := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h}); err != nil {
					return fmt.Errorf("release %s: %w", src, err)
				}
				if err := fc.RenameFile(
					internal.RenameFileOptions{Src: src, Dst: dst},
				); err != nil {
					return fmt.Errorf("rename %s to %s: %w", src, dst, err)
				}
				h, err = fc.OpenFile(
					internal.OpenFileOptions{Name: dst, Flags: os.O_RDONLY, Mode: 0600},
				)
				if err != nil {
					return fmt.Errorf("open %s: %w", dst, err)
				}
				buf := make([]byte, len(data))
				n, readErr := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: buf})
				releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
				if readErr != nil || n != len(data) || !bytes.Equal(buf, data) {
					return fmt.Errorf("read %s: got %q (%d bytes), error %v", dst, buf, n, readErr)
				}
				if releaseErr != nil {
					return fmt.Errorf("release %s: %w", dst, releaseErr)
				}
			}
			return nil
		})
	}

	for worker := 0; worker < openWorkers; worker++ {
		run(func() error {
			for i := 0; i < renameRounds; i++ {
				h, err := fc.OpenFile(
					internal.OpenFileOptions{Name: stable, Flags: os.O_RDONLY, Mode: 0600},
				)
				if err != nil {
					return err
				}
				buf := make([]byte, len("stable"))
				n, readErr := fc.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: buf})
				releaseErr := fc.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
				if readErr != nil || n != len(buf) || string(buf) != "stable" {
					return fmt.Errorf("stable read: got %q (%d bytes), error %v", buf, n, readErr)
				}
				if releaseErr != nil {
					return releaseErr
				}
			}
			return nil
		})
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	close(start)
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		suite.FailNow("close, rename, or open blocked behind cache eviction")
	}
	close(errs)
	for err := range errs {
		suite.NoError(err)
	}

	flock := fc.fileLocks.Get(stable)
	flock.Lock()
	suite.Equal(uint32(0), flock.Count())
	flock.Unlock()
	suite.Eventually(func() bool {
		_, err := os.Stat(filepath.Join(suite.cache_path, stable))
		return os.IsNotExist(err)
	}, 10*time.Second, 10*time.Millisecond)
}

func (suite *fileCacheTestSuite) TestTruncateFileNotInCache() {
	defer suite.cleanupTest()
	// Setup
	path := "file30"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0777})
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))

	// Chmod
	size := 1024
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: path, NewSize: int64(size)},
	)
	suite.assert.NoError(err)

	// Path in fake storage should be updated
	info, _ := os.Stat(filepath.Join(suite.fake_storage_path, path))
	suite.assert.EqualValues(info.Size(), size)
}

func (suite *fileCacheTestSuite) TestTruncateFileCase3() {
	defer suite.cleanupTest()
	// Setup
	path := "file31"
	createHandle, _ := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path, Mode: 0666},
	)
	err := suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: createHandle})
	suite.assert.NoError(err)

	// Path should be in the file cache
	suite.assert.FileExists(filepath.Join(suite.cache_path, path))
	// Path should be in fake storage
	suite.assert.FileExists(filepath.Join(suite.fake_storage_path, path))

	// Chmod
	size := 1024
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: path, NewSize: int64(size)},
	)
	suite.assert.NoError(err)
	// Path in fake storage and file cache should be updated
	info, _ := os.Stat(filepath.Join(suite.cache_path, path))
	suite.assert.EqualValues(info.Size(), size)
	info, _ = os.Stat(filepath.Join(suite.fake_storage_path, path))
	suite.assert.EqualValues(info.Size(), size)

	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestTruncateFileCase2() {
	defer suite.cleanupTest()
	// Default is to not create empty files on create file to support immutable storage.
	path := "file32"
	_, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	suite.assert.NoError(err)

	size := 1024
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: path, NewSize: int64(size)},
	)
	suite.assert.NoError(err)

	// Path should be in the file cache and size should be updated
	info, err := os.Stat(filepath.Join(suite.cache_path, path))
	suite.assert.NoError(err)
	suite.assert.EqualValues(info.Size(), size)

	// Path should not be in fake storage
	// With new changes we always download and then truncate so file will exists in local path
	// _, err = os.Stat(suite.fake_storage_path + "/" + path)
}

func (suite *fileCacheTestSuite) TestTruncateFileHandleNoOpDoesNotSetDirty() {
	defer suite.cleanupTest()

	suite.fileCache.createEmptyFile = true
	path := "file32a"

	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	suite.assert.NoError(err)
	suite.assert.False(
		handle.Dirty(),
		"new handle should start clean when create-empty-file is enabled",
	)

	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: path, NewSize: 0, Handle: handle},
	)
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty(), "no-op truncate should not mark handle dirty")

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestDirtyCountTracksWriteAndFlush() {
	defer suite.cleanupTest()

	suite.fileCache.createEmptyFile = true
	path := "dirty_count_file"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: path, Mode: 0666})
	suite.assert.NoError(err)

	flock := suite.fileCache.fileLocks.Get(path)
	suite.assert.EqualValues(0, flock.DirtyCount(), "handle should start clean")

	_, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{
		Handle: handle,
		Data:   []byte("abc"),
		Offset: 0,
	})
	suite.assert.NoError(err)
	suite.assert.True(handle.Dirty())
	suite.assert.EqualValues(1, flock.DirtyCount(), "dirty count should be updated after write")

	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	suite.assert.EqualValues(0, flock.DirtyCount(), "dirty count should be cleared after flush")

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestZZMountPathConflict() {
	defer suite.cleanupTest()
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)

	fileCache := NewFileCacheComponent()
	err := config.ReadConfigFromReader(strings.NewReader(configuration))
	suite.assert.NoError(err)
	config.Set("mount-path", suite.cache_path)
	err = fileCache.Configure(true)
	suite.assert.Error(err)
	suite.assert.Contains(err.Error(), "[tmp-path is same as mount path]")
}

// This test does not run on Windows unless you have admin rights since
// creating symlinks is only allowed as an admin
func (suite *fileCacheTestSuite) TestCachePathSymlink() {
	// Ignore test on Windows so pass a true test so the test passes
	if runtime.GOOS == "windows" {
		return
	}

	defer suite.cleanupTest()
	// Setup
	suite.cleanupTest()
	err := os.Mkdir(suite.cache_path, 0777)
	defer os.RemoveAll(suite.cache_path)
	suite.assert.NoError(err)
	symlinkPath := suite.cache_path + ".lnk"
	err = os.Symlink(suite.cache_path, symlinkPath)
	defer os.Remove(symlinkPath)
	suite.assert.NoError(err)
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n\nloopbackfs:\n  path: %s",
		symlinkPath,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(configuration)
	file := "file39"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	testData := "test data"
	data := []byte(testData)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)

	handle, _ = suite.fileCache.OpenFile(internal.OpenFileOptions{Name: file, Mode: 0777})

	output := make([]byte, 9)
	n, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: output},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(9, n)
	suite.assert.Equal(data, output)
}

func (suite *fileCacheTestSuite) TestZZOffloadIO() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	configuration := fmt.Sprintf(
		"file_cache:\n  path: %s\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		minimumFileCacheTimeout,
		suite.fake_storage_path,
	)

	suite.setupTestHelper(configuration)

	file := "file40"
	handle, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)
	suite.assert.True(handle.Cached())

	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestZZZZLazyWrite() {
	defer suite.cleanupTest()
	suite.fileCache.lazyWrite = true

	file := "file101"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	data := make([]byte, 10*1024*1024)
	_, _ = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	_ = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})

	// As lazy write is enabled flush shall not upload the file
	suite.assert.True(handle.Dirty())

	// File is uploaded async on close
	_ = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	// Wait for the upload
	for i := 0; i < 50 && handle.Dirty(); i++ {
		time.Sleep(100 * time.Millisecond)
	}

	suite.assert.False(handle.Dirty())

	// cleanup
	suite.fileCache.lazyWrite = false
}

func (suite *fileCacheTestSuite) TestStatFS() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	cacheTimeout := 5
	maxSizeMb := 2
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  max-size-mb: %d\n  offload-io: true\n  timeout-sec: %d\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		maxSizeMb,
		cacheTimeout,
		suite.fake_storage_path,
	)
	_ = os.Mkdir(suite.cache_path, 0777)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	file := "file41"
	handle, _ := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: file, Mode: 0777})
	data := make([]byte, 1024*1024)
	_, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	err = suite.fileCache.FlushFile(internal.FlushFileOptions{Handle: handle})
	suite.assert.NoError(err)
	stat, ret, err := suite.fileCache.StatFs()
	suite.assert.True(ret)
	suite.assert.NoError(err)
	suite.assert.NotEqual(&common.Statfs_t{}, stat)

	// Added additional checks for StatFS
	suite.assert.Equal(int64(4096), stat.Bsize)
	suite.assert.Equal(int64(4096), stat.Frsize)
	suite.assert.Equal(uint64(512), stat.Blocks)
	suite.assert.Equal(uint64(255), stat.Namemax)
}

func (suite *fileCacheTestSuite) TestReadFileWithRefresh() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Configure to create empty files so we create the file in cloud storage
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  refresh-sec: 1\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	path := "file42"
	byteArr := []byte("test data")
	err := os.WriteFile(filepath.Join(suite.fake_storage_path, path), byteArr, 0777)
	suite.assert.NoError(err)

	data := make([]byte, 20)
	options := internal.OpenFileOptions{Name: path, Mode: 0777}
	// Read file once and we shall get the same data
	handle, err := suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	n, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(len(byteArr), n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Modify the file in background but we shall still get the old data
	byteArr = []byte("test data1")
	err = os.WriteFile(suite.fake_storage_path+"/"+path, byteArr, 0777)
	suite.assert.NoError(err)
	handle, err = suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	n, err = suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(9, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Now wait for refresh timeout and we shall get the updated content on next read
	byteArr = []byte("test data123456")
	err = os.WriteFile(suite.fake_storage_path+"/"+path, byteArr, 0777)
	suite.assert.NoError(err)
	time.Sleep(1 * time.Second)
	handle, err = suite.fileCache.OpenFile(options)
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	n, err = suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(15, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) TestHardLimitOnSize() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	// Configure to create empty files so we create the file in cloud storage
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  hard-limit: true\n  max-size-mb: 2\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	data := make([]byte, 3*MB)
	pathbig := "filebig"
	err := os.WriteFile(suite.fake_storage_path+"/"+pathbig, data, 0777)
	suite.assert.NoError(err)

	data = make([]byte, 1*MB)
	pathsmall := "filesmall"
	err = os.WriteFile(suite.fake_storage_path+"/"+pathsmall, data, 0777)
	suite.assert.NoError(err)

	f, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{
			Name:  pathsmall,
			Flags: os.O_RDONLY,
			Mode:  suite.fileCache.defaultPermission,
		},
	)
	suite.assert.NoError(err)
	suite.assert.False(f.Dirty())
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try opening bigger file which shall fail due to hardlimit
	bigHandle, err := suite.fileCache.OpenFile(
		internal.OpenFileOptions{
			Name:  pathbig,
			Flags: os.O_RDONLY,
			Mode:  suite.fileCache.defaultPermission,
		},
	)
	suite.assert.Error(err)
	suite.assert.Nil(bigHandle)
	suite.assert.Equal(syscall.ENOSPC, err)

	// try writing a small file
	options1 := internal.CreateFileOptions{Name: pathsmall + "_new", Mode: 0777}
	f, err = suite.fileCache.CreateFile(options1)
	suite.assert.NoError(err)
	data = make([]byte, 1*MB)
	n, err := suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: f, Offset: 0, Data: data},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(1*MB, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try writing a bigger file
	options1 = internal.CreateFileOptions{Name: pathbig + "_new", Mode: 0777}
	f, err = suite.fileCache.CreateFile(options1)
	suite.assert.NoError(err)
	data = make([]byte, 3*MB)
	n, err = suite.fileCache.WriteFile(&internal.WriteFileOptions{Handle: f, Offset: 0, Data: data})
	suite.assert.Error(err)
	suite.assert.Equal(0, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: f})
	suite.assert.NoError(err)

	// try opening small file
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: pathsmall, NewSize: 1 * MB},
	)
	suite.assert.NoError(err)

	// try opening small file
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: pathsmall, NewSize: 3 * MB},
	)
	suite.assert.Error(err)
}

// The hard limit must account for everything in the cache, not just the file being written.
func (suite *fileCacheTestSuite) TestHardLimitAcrossFiles() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated
	config := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  hard-limit: true\n  max-size-mb: 2\n\nloopbackfs:\n  path: %s",
		suite.cache_path,
		suite.fake_storage_path,
	)
	suite.setupTestHelper(config)

	first, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: "first", Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: first, Offset: 0, Data: make([]byte, 3*MB/2)},
	)
	suite.assert.NoError(err)
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: first}))

	second, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: "second", Mode: 0777},
	)
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: second, Offset: 0, Data: make([]byte, MB)},
	)
	suite.assert.Equal(syscall.ENOSPC, err)

	// freeing space lets the write through
	suite.assert.NoError(suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: "first"}))
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: second, Offset: 0, Data: make([]byte, MB)},
	)
	suite.assert.NoError(err)
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: second}))
}

// Every operation that changes the size of a cached file must update the tracked cache usage.
func (suite *fileCacheTestSuite) TestCacheSizeTracking() {
	defer suite.cleanupTest()
	used := func() int64 { return suite.fileCache.cacheSize.Used() }
	baseline := used()

	// write
	a, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: "a", Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: a, Offset: 0, Data: make([]byte, 1000)},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(baseline+1000, used())
	// overwriting existing data does not grow the file
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: a, Offset: 500, Data: make([]byte, 1000)},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(baseline+1500, used())

	// truncate through a handle
	err = suite.fileCache.TruncateFile(
		internal.TruncateFileOptions{Name: "a", Handle: a, NewSize: 1200},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(baseline+1200, used())
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: a}))

	// truncate by path
	err = suite.fileCache.TruncateFile(internal.TruncateFileOptions{Name: "a", NewSize: 1100})
	suite.assert.NoError(err)
	suite.assert.Equal(baseline+1100, used())

	// rename over a cached file
	b, err := suite.fileCache.CreateFile(internal.CreateFileOptions{Name: "b", Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.WriteFile(
		&internal.WriteFileOptions{Handle: b, Offset: 0, Data: make([]byte, 300)},
	)
	suite.assert.NoError(err)
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: b}))
	suite.assert.Equal(baseline+1400, used())
	suite.assert.NoError(suite.fileCache.RenameFile(internal.RenameFileOptions{Src: "a", Dst: "b"}))
	suite.assert.Equal(baseline+1100, used())

	// delete
	suite.assert.NoError(suite.fileCache.DeleteFile(internal.DeleteFileOptions{Name: "b"}))
	suite.assert.Equal(baseline, used())

	// download
	suite.assert.NoError(
		os.WriteFile(filepath.Join(suite.fake_storage_path, "c"), make([]byte, 2000), 0777),
	)
	c, err := suite.fileCache.OpenFile(internal.OpenFileOptions{Name: "c", Mode: 0777})
	suite.assert.NoError(err)
	_, err = suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: c, Offset: 0, Data: make([]byte, 10)},
	)
	suite.assert.NoError(err)
	suite.assert.Equal(baseline+2000, used())
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: c}))

	// create over a cached file truncates it
	c, err = suite.fileCache.CreateFile(internal.CreateFileOptions{Name: "c", Mode: 0777})
	suite.assert.NoError(err)
	suite.assert.Equal(baseline, used())
	suite.assert.NoError(suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: c}))
}

func (suite *fileCacheTestSuite) TestHandleDataChange() {
	defer suite.cleanupTest()

	path := "file43"
	err := os.WriteFile(suite.fake_storage_path+"/"+path, []byte("test data"), 0777)
	suite.assert.NoError(err)

	data := make([]byte, 20)
	options := internal.OpenFileOptions{Name: path, Flags: os.O_RDONLY, Mode: 0777}

	// Read file once and we shall get the same data
	handle, err := suite.fileCache.OpenFile(options)
	handlemap.Add(handle)
	suite.assert.NoError(err)
	suite.assert.False(handle.Dirty())
	n, err := suite.fileCache.ReadInBuffer(
		&internal.ReadInBufferOptions{Handle: handle, Offset: 0, Data: data},
	)
	handle, loaded := handlemap.Load(handle.ID)
	suite.assert.True(loaded)
	suite.assert.NoError(err)
	suite.assert.Equal(9, n)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)
}

// create a list of empty directories in local and storage and then try to delete those to validate empty directories
// are allowed be to deleted but non empty are not
func (suite *fileCacheTestSuite) TestDeleteDirectory() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default file cache generated

	config := fmt.Sprintf("file_cache:\n  path: %s\n  timeout-sec: 1000\n\nloopbackfs:\n  path: %s",
		suite.cache_path, suite.fake_storage_path)
	suite.setupTestHelper(
		config,
	) // setup a new file cache with a custom config (teardown will occur after the test as usual)

	// Create local and remote dir structures
	suite.createLocalDirectoryStructure()
	suite.createRemoteDirectoryStructure()

	// Create a file in the some random directories
	file := "file43"
	h, err := suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path.Join("a", "b", "c", "d", file), Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	h, err = suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path.Join("a", "b", file), Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	h, err = suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path.Join("h", "l", "m", file), Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)

	// Check directories are counted as non empty right now
	empty := suite.fileCache.IsDirEmpty(internal.IsDirEmptyOptions{Name: path.Join("a")})
	suite.assert.False(empty)

	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("a", "b", "c", "d")},
	)
	suite.assert.False(empty)

	// Validate one empty directory as well
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("a", "b", "e", "f")},
	)
	suite.assert.True(empty)

	// Delete file from one of the directory and validate its empty now, but its parent is not empty
	err = suite.fileCache.DeleteFile(
		internal.DeleteFileOptions{Name: path.Join("a", "b", "c", "d", file)},
	)
	suite.assert.NoError(err)

	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("a", "b", "c", "d")},
	)
	suite.assert.True(empty)
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("a", "b", "c")},
	)
	suite.assert.False(empty)

	// Delete file only locally and not on remote and validate the directory is still not empty
	h, err = suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path.Join("h", "l", "m", "n", file), Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.False(empty)

	os.Remove(filepath.Join(suite.cache_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.False(empty)
	os.Remove(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.True(empty)

	// Delete file only on remote and not on local and validate the directory is still not empty
	h, err = suite.fileCache.CreateFile(
		internal.CreateFileOptions{Name: path.Join("h", "l", "m", "n", file), Mode: 0777},
	)
	suite.assert.NoError(err)
	suite.assert.NotNil(h)
	err = suite.fileCache.ReleaseFile(internal.ReleaseFileOptions{Handle: h})
	suite.assert.NoError(err)
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.False(empty)

	os.Remove(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.False(empty)
	os.Remove(filepath.Join(suite.cache_path, "h", "l", "m", "n", file))
	empty = suite.fileCache.IsDirEmpty(
		internal.IsDirEmptyOptions{Name: path.Join("h", "l", "m", "n")},
	)
	suite.assert.True(empty)
}

func (suite *fileCacheTestSuite) createLocalDirectoryStructure() {
	err := os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "c", "d"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "e", "f"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "a", "b", "e", "g"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.cache_path, "h", "l", "m", "n"), 0777)
	suite.assert.NoError(err)
}

func (suite *fileCacheTestSuite) createRemoteDirectoryStructure() {
	err := os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "c", "d"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "e", "f"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "a", "b", "e", "g"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "h", "i", "j", "k"), 0777)
	suite.assert.NoError(err)

	err = os.MkdirAll(filepath.Join(suite.fake_storage_path, "h", "l", "m", "n"), 0777)
	suite.assert.NoError(err)
}

// TestOpenFileDownloadFailure tests that when CopyToFile fails during OpenFile,
// the correct download error is returned (not the cleanup error) and the
// partially downloaded file is removed from the cache.
func (suite *fileCacheTestSuite) TestOpenFileDownloadFailure() {
	// Create a mock controller and component
	mockCtrl := gomock.NewController(suite.T())
	defer mockCtrl.Finish()

	mockComponent := internal.NewMockComponent(mockCtrl)

	// Create a new file cache with the mock component
	// First, stop the default file cache
	err := suite.fileCache.Stop()
	suite.assert.NoError(err)
	err = suite.loopback.Stop()
	suite.assert.NoError(err)

	randStr := randomString(8)
	cachePath := filepath.Join(home_dir, "file_cache"+randStr)
	defaultConfig := fmt.Sprintf(
		"file_cache:\n  path: %s\n  offload-io: true\n  timeout-sec: 0",
		cachePath,
	)

	err = config.ReadConfigFromReader(strings.NewReader(defaultConfig))
	suite.assert.NoError(err)

	fileCache := NewFileCacheComponent()
	fileCache.SetNextComponent(mockComponent)
	err = fileCache.Configure(true)
	suite.assert.NoError(err)

	// Expect Start and Stop calls
	mockComponent.EXPECT().Start(gomock.Any()).Return(nil).Times(1)
	mockComponent.EXPECT().Stop().Return(nil).Times(1)
	mockComponent.EXPECT().CloudConnected().Return(true).AnyTimes()

	err = mockComponent.Start(context.Background())
	suite.assert.NoError(err)

	err = fileCache.Start(context.Background())
	suite.assert.NoError(err)

	fc := fileCache.(*FileCache)

	// Test file path
	path := "test_download_failure.txt"
	localPath := filepath.Join(cachePath, path)

	// Set up expectations for GetAttr to return a valid file that exists in storage
	mockComponent.EXPECT().
		GetAttr(gomock.Any()).
		Return(&internal.ObjAttr{
			Path:  path,
			Name:  filepath.Base(path),
			Size:  1024,
			Mode:  0644,
			Flags: internal.NewFileBitMap(),
		}, nil).
		AnyTimes()

	// Set up expectation for CopyToFile to fail with a download error
	downloadErr := fmt.Errorf("simulated download failure")
	mockComponent.EXPECT().
		CopyToFile(gomock.Any()).
		Return(downloadErr).
		Times(1)

	// OpenFile uses lazy open, so the download is triggered on the first read
	handle, err := fc.OpenFile(internal.OpenFileOptions{Name: path, Mode: 0644})
	suite.assert.NoError(err)
	suite.assert.NotNil(handle)

	_, err = fc.ReadInBuffer(&internal.ReadInBufferOptions{
		Handle: handle,
		Offset: 0,
		Data:   make([]byte, 16),
	})

	// Assert that the error returned contains the download error, not a cleanup error
	suite.assert.Error(err)
	suite.assert.ErrorContains(err, downloadErr.Error())

	// Verify that the partially downloaded file was cleaned up from the cache
	_, statErr := os.Stat(localPath)
	suite.assert.True(
		os.IsNotExist(statErr),
		"Partially downloaded file should be cleaned up from cache",
	)

	err = fc.ReleaseFile(internal.ReleaseFileOptions{Handle: handle})
	suite.assert.NoError(err)

	// Clean up
	err = fc.Stop()
	suite.assert.NoError(err)
	err = mockComponent.Stop()
	suite.assert.NoError(err)
	os.RemoveAll(cachePath)

	// Restart the default file cache for other tests
	suite.loopback = newLoopbackFS()
	suite.fileCache = newTestFileCache(suite.loopback)
	err = suite.loopback.Start(context.Background())
	suite.assert.NoError(err)
	err = suite.fileCache.Start(context.Background())
	suite.assert.NoError(err)
}

// In order for 'go test' to run this suite, we need to create
// a normal test function and pass our suite to suite.Run
func TestFileCacheTestSuite(t *testing.T) {
	suite.Run(t, new(fileCacheTestSuite))
}
