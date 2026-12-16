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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/internal"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type lruPolicyTestSuite struct {
	suite.Suite
	assert *assert.Assertions
	policy *lruPolicy
}

var cache_path = filepath.Join(home_dir, "file_cache"+randomString(8))

func (suite *lruPolicyTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic(fmt.Sprintf("Unable to set silent logger as default: %v", err))
	}
	suite.assert = assert.New(suite.T())

	err = os.Mkdir(cache_path, fs.FileMode(0777))
	suite.assert.NoError(err)

	config := cachePolicyConfig{
		tmpPath:       cache_path,
		cacheTimeout:  1,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		fileLocks:     &common.LockMap{},
		pendingOps:    &sync.Map{},
	}

	suite.setupTestHelper(config)
}

func (suite *lruPolicyTestSuite) setupTestHelper(config cachePolicyConfig) {
	err := os.MkdirAll(config.tmpPath, fs.FileMode(0777))
	suite.assert.NoError(err)

	suite.policy = NewLRUPolicy(config).(*lruPolicy)

	err = suite.policy.StartPolicy()
	suite.assert.NoError(err)
}

func (suite *lruPolicyTestSuite) cleanupTest() {
	err := suite.policy.ShutdownPolicy()
	suite.assert.NoError(err)

	err = os.RemoveAll(cache_path)
	if err != nil {
		fmt.Printf(
			"lruPolicyTestSuite::cleanupTest : os.RemoveAll(%s) failed [%v]\n",
			cache_path,
			err,
		)
	}
}

// add named item to local cache filesystem, and cache policy data structure
func (suite *lruPolicyTestSuite) createLocalPath(localPath string, isDir bool) {
	var err error
	suite.policy.CacheValid(localPath)
	if isDir {
		err = os.Mkdir(localPath, os.FileMode(0777))
		suite.assert.NoError(err)
	} else {
		fh, err := os.Create(localPath)
		suite.assert.NoError(err)
		err = fh.Close()
		suite.assert.NoError(err)
	}
}

// Generate hierarchy:
// a/
//
//	 a/c1/
//	  a/c1/gc1
//		a/c2
//
// ab/
//
//	ab/c1
//
// ac
func (suite *lruPolicyTestSuite) generateNestedDirectory(
	aPath string,
) ([]string, []string, []string) {
	localBasePath := filepath.Join(suite.policy.tmpPath, internal.TruncateDirName(aPath))
	suite.createLocalPath(localBasePath, true)
	c1 := filepath.Join(localBasePath, "c1")
	suite.createLocalPath(c1, true)
	gc1 := filepath.Join(c1, "gc1")
	suite.createLocalPath(gc1, false)
	c2 := filepath.Join(localBasePath, "c2")
	suite.createLocalPath(c2, false)
	aPaths := []string{localBasePath, c1, gc1, c2}

	abPath := localBasePath + "b"
	suite.createLocalPath(abPath, true)
	abc1 := filepath.Join(abPath, "c1")
	suite.createLocalPath(abc1, false)
	abPaths := []string{abPath, abc1}

	acPath := localBasePath + "c"
	suite.createLocalPath(acPath, false)
	acPaths := []string{acPath}

	var allPaths []string
	copy(allPaths, aPaths)
	allPaths = append(allPaths, abPaths...)
	allPaths = append(allPaths, acPaths...)
	// Validate the paths were setup correctly and all paths exist
	for _, path := range allPaths {
		_, err := os.Stat(path)
		suite.assert.NoError(err)
	}

	return aPaths, abPaths, acPaths
}

func (suite *lruPolicyTestSuite) TestDefault() {
	defer suite.cleanupTest()
	suite.assert.Equal("lru", suite.policy.Name())
	suite.assert.EqualValues(1, suite.policy.cacheTimeout) // cacheTimeout does not change
	suite.assert.EqualValues(defaultMaxEviction, suite.policy.maxEviction)
	suite.assert.Equal(0, int(suite.policy.maxSizeMB))
	suite.assert.Equal(defaultMaxThreshold, int(suite.policy.highThreshold))
	suite.assert.Equal(defaultMinThreshold, int(suite.policy.lowThreshold))
}

func (suite *lruPolicyTestSuite) TestUpdateConfig() {
	defer suite.cleanupTest()
	config := cachePolicyConfig{
		tmpPath:       cache_path,
		cacheTimeout:  120,
		maxEviction:   100,
		maxSizeMB:     10,
		highThreshold: 70,
		lowThreshold:  20,
		fileLocks:     &common.LockMap{},
		pendingOps:    &sync.Map{},
	}
	err := suite.policy.UpdateConfig(config)
	suite.assert.NoError(err)

	suite.assert.NotEqualValues(120, suite.policy.cacheTimeout) // cacheTimeout does not change
	suite.assert.EqualValues(1, suite.policy.cacheTimeout)      // cacheTimeout does not change
	suite.assert.EqualValues(100, suite.policy.maxEviction)
	suite.assert.Equal(10, int(suite.policy.maxSizeMB))
	suite.assert.Equal(70, int(suite.policy.highThreshold))
	suite.assert.Equal(20, int(suite.policy.lowThreshold))
}

func (suite *lruPolicyTestSuite) TestCacheValid() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.True(ok)
	suite.assert.NotNil(n)
	node := n.(*lruNode)
	suite.assert.Equal("temp", node.name)
	suite.assert.Equal(int64(1), node.usage.Load())
}

func (suite *lruPolicyTestSuite) TestCachePurge() {
	defer suite.cleanupTest()
	suite.cleanupTest() // teardown the default policy generated

	config := cachePolicyConfig{
		tmpPath:       cache_path,
		cacheTimeout:  1,
		maxEviction:   defaultMaxEviction,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		fileLocks:     &common.LockMap{},
		pendingOps:    &sync.Map{},
	}
	suite.setupTestHelper(config)

	// test policy cache data
	suite.policy.CacheValid("temp")
	suite.policy.CachePurge("temp")

	n, ok := suite.policy.nodeMap.Load("temp")
	suite.assert.False(ok)
	suite.assert.Nil(n)

	// test synchronous file and folder deletion
	// purge all aPaths, in reverse order
	aPaths, abPaths, acPaths := suite.generateNestedDirectory("temp")
	for _, aPath := range slices.Backward(aPaths) {
		suite.policy.CachePurge(aPath)
	}

	// validate all aPaths were deleted
	for _, path := range aPaths {
		suite.assert.NoFileExists(path)
		suite.assert.NoDirExists(path)
	}
	// validate other paths were not touched
	var otherPaths []string
	copy(otherPaths, abPaths)
	otherPaths = append(otherPaths, acPaths...)
	for _, path := range otherPaths {
		_, err := os.Stat(path)
		suite.assert.NoError(err)
	}
}

func (suite *lruPolicyTestSuite) TestDeleteItemSkipsSyncPending() {
	defer suite.cleanupTest()

	localPath := filepath.Join(cache_path, "sync_pending")
	suite.createLocalPath(localPath, false)

	// Simulate eviction flow where the node has already been removed.
	suite.policy.nodeMap.Delete(localPath)

	suite.policy.pendingOps.Store("sync_pending", pendingFlags{})

	suite.policy.deleteItem(localPath)

	suite.assert.FileExists(localPath)
	_, found := suite.policy.nodeMap.Load(localPath)
	suite.assert.True(found, "cache entry should be restored when sync is pending")
}

// Eviction must not wait for a busy file lock (e.g. held by an upload in progress). The busy file is
// retried later, and other expired files are still evicted in the meantime.
func (suite *lruPolicyTestSuite) TestEvictionRetriesBusyFile() {
	defer suite.cleanupTest()

	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	busy := filepath.Join(cache_path, "busy")
	suite.Require().NoError(os.WriteFile(busy, []byte("content"), 0600))

	flock := suite.policy.fileLocks.Get("busy")
	flock.Lock()
	suite.False(suite.policy.deleteItem(busy), "deleteItem must not wait for a busy file lock")

	// expire the busy file
	suite.policy.CacheValid(busy)
	suite.Eventually(func() bool {
		return !suite.policy.IsCached(busy)
	}, 5*time.Second, 10*time.Millisecond)

	// eviction keeps working while the lock is busy
	free := filepath.Join(cache_path, "free")
	suite.Require().NoError(os.WriteFile(free, []byte("content"), 0600))
	suite.policy.CacheValid(free)
	suite.Eventually(func() bool {
		return !exists(free)
	}, 5*time.Second, 10*time.Millisecond)
	suite.True(exists(busy), "a file whose lock is busy must not be deleted")

	// once the lock is free, the busy file is deleted by a retry
	flock.Unlock()
	suite.Eventually(func() bool {
		return !exists(busy)
	}, 5*time.Second, 10*time.Millisecond)
}

func (suite *lruPolicyTestSuite) TestIsCached() {
	defer suite.cleanupTest()
	suite.policy.CacheValid("temp")

	suite.assert.True(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestIsCachedFalse() {
	defer suite.cleanupTest()
	suite.assert.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestTimeout() {
	defer suite.cleanupTest()

	suite.policy.CacheValid("temp")

	// Wait for time > cacheTimeout, the file should no longer be cached
	for i := 0; i < 300 && suite.policy.IsCached("temp"); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	suite.assert.False(suite.policy.IsCached("temp"))
}

func (suite *lruPolicyTestSuite) TestMaxEvictionDefault() {
	defer suite.cleanupTest()

	for i := 1; i < 5000; i++ {
		suite.policy.CacheValid("temp" + fmt.Sprint(i))
	}

	time.Sleep(3 * time.Second) // Wait for time > cacheTimeout, the file should no longer be cached

	for i := 1; i < 5000; i++ {
		suite.assert.False(suite.policy.IsCached("temp" + fmt.Sprint(i)))
	}
}

func (suite *lruPolicyTestSuite) TestMaxEviction() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	config := cachePolicyConfig{
		tmpPath:       cache_path,
		cacheTimeout:  1,
		maxEviction:   5,
		maxSizeMB:     0,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		fileLocks:     &common.LockMap{},
		pendingOps:    &sync.Map{},
	}

	suite.setupTestHelper(config)

	for i := 1; i < 5; i++ {
		suite.policy.CacheValid("temp" + fmt.Sprint(i))
	}

	time.Sleep(3 * time.Second) // Wait for time > cacheTimeout, the file should no longer be cached

	for i := 1; i < 5; i++ {
		suite.assert.False(suite.policy.IsCached("temp" + fmt.Sprint(i)))
	}
}

func (suite *lruPolicyTestSuite) verifyPolicy(expectedPolicy, actualPolicy *lruPolicy) {
	for expected, actual := expectedPolicy.head, actualPolicy.head; expected != nil || actual != nil; expected, actual = expected.next, actual.next {
		switch expected {
		case expectedPolicy.currMarker:
			suite.assert.Same(actualPolicy.currMarker, actual)
		case expectedPolicy.lastMarker:
			suite.assert.Same(actualPolicy.lastMarker, actual)
		default:
			suite.assert.Equal(expected.name, actual.name)
			objName := expected.name[len(suite.policy.tmpPath)+1:]
			_, expectedPending := expectedPolicy.pendingOps.Load(objName)
			_, actualPending := actualPolicy.pendingOps.Load(objName)
			suite.assert.Equal(expectedPending, actualPending)
		}
		suite.assert.NotNil(actual, "actual list is shorter than expected")
		suite.assert.NotNil(expected, "actual list is longer than expected")
	}
}

// The timeout monitor expires nodes while file operations keep reordering the LRU list
func (suite *lruPolicyTestSuite) TestCacheValidDuringExpiry() {
	defer suite.cleanupTest()
	pathPrefix := filepath.Join(cache_path, "temp")
	deadline := time.Now().Add(2500 * time.Millisecond)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := w; time.Now().Before(deadline); i++ {
				suite.policy.CacheValid(pathPrefix + fmt.Sprint(i%2))
			}
		})
	}
	// run expiry passes the way the timeout monitor does, but much more often
	for time.Now().Before(deadline) {
		suite.policy.updateMarker()
		suite.policy.deleteExpiredNodes()
	}
	wg.Wait()
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotEmpty() {
	defer suite.cleanupTest()
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Empty(snapshot.NodeList)
	suite.assert.Zero(snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshot() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
		if i > 3 {
			suite.policy.pendingOps.Store("temp"+fmt.Sprint(i), pendingFlags{})
		}
	}
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles-i), filepath.Join(cache_path, v))
	}
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotWithTrailingMarkers() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles-i), filepath.Join(cache_path, v))
	}
	suite.assert.EqualValues(numFiles, snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(numFiles+1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotWithSurroundingMarkers() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	time.Sleep(1200 * time.Millisecond) // let timer elapse once
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles-i), filepath.Join(cache_path, v))
	}
	suite.assert.EqualValues(0, snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(numFiles+1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotWithMixedMarkers() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	time.Sleep(1200 * time.Millisecond) // let timer elapse once
	for i := numFiles + 1; i <= numFiles*2; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles*2)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles*2-i), filepath.Join(cache_path, v))
	}
	suite.assert.EqualValues(numFiles, snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(numFiles*2+1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotPendingEviction() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	time.Sleep(1200 * time.Millisecond) // let timer elapse once
	for i := numFiles + 1; i <= numFiles*2; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	suite.policy.updateMarker() // simulate pending eviction
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles*2)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles*2-i), filepath.Join(cache_path, v))
	}
	suite.assert.EqualValues(0, snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(numFiles+1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestCreateSnapshotLeadingMarkers() {
	defer suite.cleanupTest()
	// setup
	numFiles := 5
	pathPrefix := filepath.Join(cache_path, "temp")
	for i := 1; i <= numFiles; i++ {
		suite.policy.CacheValid(pathPrefix + fmt.Sprint(i))
	}
	time.Sleep(1200 * time.Millisecond) // let timer elapse once
	suite.policy.updateMarker()         // simulate pending eviction (so both markers lead)
	originalPolicy := suite.policy
	// test
	snapshot := suite.policy.createSnapshot()
	suite.cleanupTest()
	suite.setupTestHelper(originalPolicy.cachePolicyConfig)
	suite.policy.loadSnapshot(snapshot)
	// assert
	suite.assert.NotNil(snapshot)
	suite.assert.Len(snapshot.NodeList, numFiles)
	for i, v := range snapshot.NodeList {
		suite.assert.Equal(pathPrefix+fmt.Sprint(numFiles-i), filepath.Join(cache_path, v))
	}
	suite.assert.EqualValues(0, snapshot.CurrMarkerPosition)
	suite.assert.EqualValues(1, snapshot.LastMarkerPosition)
	suite.verifyPolicy(originalPolicy, suite.policy)
}

func (suite *lruPolicyTestSuite) TestSnapshotSerialization() {
	defer suite.cleanupTest()
	// setup
	snapshot := &lruPolicySnapshot{
		NodeList:           []string{"a", "b", "c"},
		CurrMarkerPosition: 1,
		LastMarkerPosition: 2,
		SyncPendingFlags:   []bool{true, false, false},
		PendingOps: map[string]pendingOpSnapshot{
			"a":              {},
			"deleted-file":   {IsDeletion: true},
			"deleted-folder": {IsDir: true, IsDeletion: true},
		},
	}
	// test
	err := snapshot.writeToFile(cache_path)
	suite.assert.NoError(err)
	snapshotFromFile, err := readSnapshotFromFile(cache_path)
	suite.assert.NoError(err)
	// assert
	suite.assert.Equal(snapshot, snapshotFromFile) // this checks deep equality
}

func (suite *lruPolicyTestSuite) TestLoadSnapshotRestoresExplicitPendingOps() {
	defer suite.cleanupTest()

	snapshot := &lruPolicySnapshot{
		NodeList:           []string{"/cached-file", "/cached-dir"},
		CurrMarkerPosition: 1,
		LastMarkerPosition: 3,
		SyncPendingFlags:   []bool{false, false},
		PendingOps: map[string]pendingOpSnapshot{
			"cached-file": {IsDeletion: true},
			"cached-dir":  {IsDir: true},
			"deleted-dir": {IsDir: true, IsDeletion: true},
		},
	}

	suite.policy.loadSnapshot(snapshot)

	for name, expected := range snapshot.PendingOps {
		value, found := suite.policy.pendingOps.Load(name)
		suite.assert.True(found, "expected pending op %s to be restored", name)
		if found {
			suite.assert.Equal(
				pendingFlags{isDir: expected.IsDir, isDeletion: expected.IsDeletion},
				value,
			)
		}
	}

	suite.assert.True(suite.policy.IsCached(filepath.Join(cache_path, "cached-file")))
	suite.assert.True(suite.policy.IsCached(filepath.Join(cache_path, "cached-dir")))
}

func (suite *lruPolicyTestSuite) TestLoadSnapshotFallsBackToSyncPendingFlags() {
	defer suite.cleanupTest()

	snapshot := &lruPolicySnapshot{
		NodeList:           []string{"/legacy-file", "/other-file"},
		CurrMarkerPosition: 0,
		LastMarkerPosition: 3,
		SyncPendingFlags:   []bool{true, false},
	}

	suite.policy.loadSnapshot(snapshot)

	value, found := suite.policy.pendingOps.Load("legacy-file")
	suite.assert.True(found)
	if found {
		suite.assert.Equal(pendingFlags{}, value)
	}

	_, found = suite.policy.pendingOps.Load("other-file")
	suite.assert.False(found)
}

func (suite *lruPolicyTestSuite) TestNoEvictionIfInPendingOps() {
	defer suite.cleanupTest()

	name := "pending_file"
	fileName := filepath.Join(cache_path, name)
	suite.policy.CacheValid(fileName)

	suite.policy.pendingOps.Store(name, pendingFlags{})

	time.Sleep(2 * time.Second)

	suite.assert.True(suite.policy.IsCached(fileName), "File in pendingOps should not be evicted")
}

func (suite *lruPolicyTestSuite) TestEvictionRespectsPendingOps() {
	defer suite.cleanupTest()

	objNames := []string{"File1", "file2", "file3", "file4"}
	fileNames := []string{
		filepath.Join(cache_path, objNames[0]),
		filepath.Join(cache_path, objNames[1]),
		filepath.Join(cache_path, objNames[2]),
		filepath.Join(cache_path, objNames[3]),
	}
	for _, name := range fileNames {
		suite.policy.CacheValid(name)
	}

	suite.policy.pendingOps.Store(objNames[1], pendingFlags{})
	suite.policy.pendingOps.Store(objNames[3], pendingFlags{})

	time.Sleep(3 * time.Second)

	suite.assert.False(suite.policy.IsCached(fileNames[0]), "file1 should be evicted")
	suite.assert.True(
		suite.policy.IsCached(fileNames[1]),
		"file2 should NOT be evicted (in pendingOps)",
	)
	suite.assert.False(suite.policy.IsCached(fileNames[2]), "file3 should be evicted")
	suite.assert.True(
		suite.policy.IsCached(fileNames[3]),
		"file4 should NOT be evicted (in pendingOps)",
	)
}

// When an expiry pass stops at max-eviction, the files it leaves behind must stay correctly linked,
// including after one of them is used again or purged.
func (suite *lruPolicyTestSuite) TestPartialEvictionKeepsListLinked() {
	defer suite.cleanupTest()
	suite.cleanupTest()

	suite.setupTestHelper(cachePolicyConfig{
		tmpPath:       cache_path,
		maxEviction:   2,
		highThreshold: defaultMaxThreshold,
		lowThreshold:  defaultMinThreshold,
		fileLocks:     &common.LockMap{},
		pendingOps:    &sync.Map{},
	})
	p := suite.policy
	path := func(name string) string { return filepath.Join(cache_path, name) }

	for _, name := range []string{"a", "b", "c", "d"} {
		p.CacheValid(path(name))
	}
	// Expire all four files, then evict only the two newest because max-eviction is 2.
	p.updateMarker()
	p.updateMarker()
	p.deleteExpiredNodes()
	suite.Equal([]string{"__", "##", path("b"), path("a")}, suite.listNodes())

	p.cacheValidate(path("b"), false)
	suite.Equal([]string{path("b"), "__", "##", path("a")}, suite.listNodes())

	p.removeNode(path("a"))
	suite.Equal([]string{path("b"), "__", "##"}, suite.listNodes())
}

// listNodes returns the names in the LRU list, failing on a loop or a broken back link.
func (suite *lruPolicyTestSuite) listNodes() []string {
	var names []string
	var prev *lruNode
	seen := make(map[*lruNode]bool)
	for node := suite.policy.head; node != nil; node = node.next {
		suite.Require().False(seen[node], "LRU list loops back to %s", node.name)
		suite.Require().Same(prev, node.prev, "wrong back link at %s", node.name)
		seen[node] = true
		names = append(names, node.name)
		prev = node
	}
	return names
}

func TestLRUPolicyTestSuite(t *testing.T) {
	suite.Run(t, new(lruPolicyTestSuite))
}
