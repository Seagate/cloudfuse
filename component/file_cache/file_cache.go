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
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/cache_size"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/handlemap"
	"github.com/Seagate/cloudfuse/internal/stats_manager"
	cron "github.com/netresearch/go-cron"
)

// Common structure for Component
type FileCache struct {
	internal.BaseComponent

	tmpPath   string          // uses os.Separator (filepath.Join)
	fileLocks *common.LockMap // uses object name (common.JoinUnixFilepath)
	policy    cachePolicy

	createEmptyFile bool
	allowNonEmpty   bool
	cacheTimeout    float64
	policyTrace     bool
	missedChmodList sync.Map      // uses object name (common.JoinUnixFilepath)
	pendingOps      sync.Map      // uses object name (common.JoinUnixFilepath)
	pendingOpAdded  chan struct{} // signals when a pending operation is queued
	mountPath       string        // uses os.Separator (filepath.Join)
	allowOther      bool
	offloadIO       bool
	offlineAccess   bool
	maxCacheSizeMB  float64
	cacheSize       *cache_size.Tracker // bytes used under tmpPath, shared with the cache policy

	defaultPermission os.FileMode

	refreshSec        uint32
	hardLimit         bool
	diskHighWaterMark float64

	lazyWrite    bool
	fileCloseOpt sync.WaitGroup

	componentStopping     chan struct{}
	pendingOpsWorker      sync.WaitGroup
	schedule              WeeklySchedule
	activeWindows         atomic.Int32
	scheduleLock          sync.RWMutex  // guards startScheduledUploads and window open/close transitions
	startScheduledUploads chan struct{} // closed while uploads are allowed
	cronScheduler         *cron.Cron
}

// Structure defining your config parameters
type FileCacheOptions struct {
	// e.g. var1 uint32 `config:"var1"`
	TmpPath string `config:"path"   yaml:"path,omitempty"`
	Policy  string `config:"policy" yaml:"policy,omitempty"`

	Timeout     uint32 `config:"timeout-sec"  yaml:"timeout-sec,omitempty"`
	MaxEviction uint32 `config:"max-eviction" yaml:"max-eviction,omitempty"`

	MaxSizeMB     float64 `config:"max-size-mb"    yaml:"max-size-mb,omitempty"`
	HighThreshold uint32  `config:"high-threshold" yaml:"high-threshold,omitempty"`
	LowThreshold  uint32  `config:"low-threshold"  yaml:"low-threshold,omitempty"`

	CreateEmptyFile bool `config:"create-empty-file"    yaml:"create-empty-file,omitempty"`
	AllowNonEmpty   bool `config:"allow-non-empty-temp" yaml:"allow-non-empty-temp,omitempty"`
	CleanupOnStart  bool `config:"cleanup-on-start"     yaml:"cleanup-on-start,omitempty"`

	BlockOfflineAccess bool `config:"block-offline-access" yaml:"block-offline-access,omitempty"`
	EnablePolicyTrace  bool `config:"policy-trace"         yaml:"policy-trace,omitempty"`
	OffloadIO          bool `config:"offload-io"           yaml:"offload-io,omitempty"`

	RefreshSec uint32 `config:"refresh-sec" yaml:"refresh-sec,omitempty"`
	HardLimit  bool   `config:"hard-limit"  yaml:"hard-limit,omitempty"`
}

type openFileOptions struct {
	flags int
	fMode fs.FileMode
}

const (
	compName                = "file_cache"
	defaultMaxEviction      = 5000
	defaultMaxThreshold     = 80
	defaultMinThreshold     = 60
	defaultFileCacheTimeout = 216000
	minimumFileCacheTimeout = 1
	defaultCacheUpdateCount = 100
	MB                      = 1024 * 1024
)

/*
	In file cache, all calls to Open or OpenFile are done by the implementation in common,
	rather than by calling os.Open or os.OpenFile. This is due to an issue on Windows, where
	the implementation in os is not correct.

	If we are on Windows, we need to use our custom OpenFile or Open function which allows a file
	in the file cache to be deleted and renamed when open, which our codebase relies on.
	See the following issue to see why we need to do this ourselves
	https://github.com/golang/go/issues/32088
*/

// Verification to check satisfaction criteria with Component Interface
var _ internal.Component = &FileCache{}

var fileCacheStatsCollector *stats_manager.StatsCollector

func (fc *FileCache) Name() string {
	return compName
}

func (fc *FileCache) SetName(name string) {
	fc.BaseComponent.SetName(name)
}

func (fc *FileCache) SetNextComponent(nc internal.Component) {
	fc.BaseComponent.SetNextComponent(nc)
}

func (fc *FileCache) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.LevelMid()
}

// Start : Pipeline calls this method to start the component functionality
//
//	this shall not block the call otherwise pipeline will not start
func (fc *FileCache) Start(ctx context.Context) error {
	log.Trace("Starting component : %s", fc.Name())

	if fc.policy == nil {
		return fmt.Errorf("config error in %s error [cache policy missing]", fc.Name())
	}

	err := fc.policy.StartPolicy()
	if err != nil {
		return fmt.Errorf("config error in %s error [fail to start policy]", fc.Name())
	}

	// create stats collector for file cache
	fileCacheStatsCollector = stats_manager.NewStatsCollector(fc.Name())
	log.Debug("Starting file cache stats collector")

	// setup async uploads
	fc.startScheduledUploads = make(chan struct{})
	fc.componentStopping = make(chan struct{})
	if len(fc.schedule) > 0 {
		log.Info("FileCache::Start : Scheduler enabled")
		fc.startScheduler()
	} else {
		close(fc.startScheduledUploads)
	}
	fc.pendingOpAdded = make(chan struct{}, 1)
	fc.pendingOpsWorker.Go(fc.servicePendingOps)

	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (fc *FileCache) Stop() error {
	log.Trace("Stopping component : %s", fc.Name())

	// stop async uploads
	close(fc.componentStopping)
	fc.pendingOpsWorker.Wait()

	// Stop the cron scheduler and wait for running jobs to complete
	if fc.cronScheduler != nil {
		log.Info("FileCache::Stop : Stopping cron scheduler")
		<-fc.cronScheduler.Stop().Done()
		log.Info("FileCache::Stop : Cron scheduler stopped")
	}

	// Wait for all async upload to complete if any
	if fc.lazyWrite {
		log.Info("FileCache::Stop : Waiting for async close to complete")
		fc.fileCloseOpt.Wait()
	}

	// handles still open at shutdown are never released, so queue their unsynced data
	handlemap.GetHandles().Range(func(_, value any) bool {
		if handle := value.(*handlemap.Handle); handle.Dirty() {
			log.Warn("FileCache::Stop : %s open at shutdown, queued for upload", handle.Path)
			fc.addPendingOp(handle.Path, pendingFlags{})
		}
		return true
	})

	_ = fc.policy.ShutdownPolicy()
	if !fc.allowNonEmpty {
		_ = common.TempCacheCleanup(fc.tmpPath)
	}

	fileCacheStatsCollector.Destroy()

	return nil
}

// GenConfig : Generate default config for the component
func (fc *FileCache) GenConfig() string {
	log.Info("FileCache::Configure : config generation started")

	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%s:", fc.Name())

	tmpPath := ""
	_ = config.UnmarshalKey("tmp-path", &tmpPath)

	directIO := false
	_ = config.UnmarshalKey("direct-io", &directIO)

	timeout := defaultFileCacheTimeout
	if directIO {
		timeout = 0
	}

	fmt.Fprintf(&sb, "\n  path: %v", common.ExpandPath(tmpPath))
	fmt.Fprintf(&sb, "\n  timeout-sec: %v", timeout)

	return sb.String()
}

// Configure : Pipeline will call this method after constructor so that you can read config and initialize yourself
//
//	Return failure if any config is not valid to exit the process
func (fc *FileCache) Configure(_ bool) error {
	log.Trace("FileCache::Configure : %s", fc.Name())

	conf := FileCacheOptions{}
	err := config.UnmarshalKey(compName, &conf)
	if err != nil {
		log.Err("FileCache: config error [invalid config attributes]")
		return fmt.Errorf("config error in %s [%w]", fc.Name(), err)
	}

	fc.createEmptyFile = conf.CreateEmptyFile
	if config.IsSet(compName + ".timeout-sec") {
		fc.cacheTimeout = max(float64(conf.Timeout), minimumFileCacheTimeout)
	} else {
		fc.cacheTimeout = float64(defaultFileCacheTimeout)
	}

	directIO := false
	_ = config.UnmarshalKey("direct-io", &directIO)

	if directIO {
		fc.cacheTimeout = 0
		log.Crit("FileCache::Configure : Direct IO mode enabled, cache timeout is set to 0")
	}

	fc.allowNonEmpty = conf.AllowNonEmpty
	fc.policyTrace = conf.EnablePolicyTrace
	fc.offloadIO = conf.OffloadIO
	fc.offlineAccess = !conf.BlockOfflineAccess
	fc.refreshSec = conf.RefreshSec
	fc.hardLimit = conf.HardLimit

	err = config.UnmarshalKey("lazy-write", &fc.lazyWrite)
	if err != nil {
		log.Err("FileCache: config error [unable to obtain lazy-write]")
		return fmt.Errorf("config error in %s [%w]", fc.Name(), err)
	}

	fc.tmpPath = filepath.Clean(common.ExpandPath(conf.TmpPath))
	if fc.tmpPath == "" || fc.tmpPath == "." {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			log.Err("FileCache: Failed to get user home directory [%s]", err.Error())
		}
		log.Warn(
			"FileCache: tmp-path not set in config file, defaulting to $HOME/.cloudfuse/file_cache",
		)
		fc.tmpPath = filepath.Join(homeDir, ".cloudfuse", "file_cache")
	}

	err = config.UnmarshalKey("mount-path", &fc.mountPath)
	if err != nil {
		log.Err("FileCache: config error [unable to obtain Mount Path]")
		return fmt.Errorf("config error in %s [%w]", fc.Name(), err)
	}
	if filepath.Clean(fc.mountPath) == filepath.Clean(fc.tmpPath) {
		log.Err("FileCache: config error [tmp-path is same as mount path]")
		return fmt.Errorf("config error in %s error [tmp-path is same as mount path]", fc.Name())
	}

	// Extract values from 'conf' and store them as you wish here
	_, err = os.Stat(fc.tmpPath)
	if isNotExist(err) {
		log.Err("FileCache: config error [tmp-path does not exist. attempting to create tmp-path.]")
		err := os.MkdirAll(fc.tmpPath, os.FileMode(0755))
		if err != nil {
			log.Err("FileCache: config error creating directory after clean [%s]", err.Error())
			return fmt.Errorf("config error in %s [%w]", fc.Name(), err)
		}
	}

	avail, _, err := common.GetAvailFree(fc.tmpPath)
	if err != nil {
		log.Err(
			"FileCache::Configure : config error %s [%s]. Assigning a default value of 4GB or if any value is assigned to .disk-size-mb in config.",
			fc.Name(),
			err.Error(),
		)
		fc.maxCacheSizeMB = 4192
	} else {
		fc.maxCacheSizeMB = math.Floor(0.8 * float64(avail) / (MB))
	}

	if config.IsSet(compName+".max-size-mb") && conf.MaxSizeMB != 0 {
		fc.maxCacheSizeMB = conf.MaxSizeMB
	}

	if fc.maxCacheSizeMB <= 0 {
		log.Err("FileCache: config error [max-size-mb must be greater than 0]")
		return fmt.Errorf(
			"config error in %s error [max-size-mb: %f must be greater than 0]",
			fc.Name(),
			fc.maxCacheSizeMB,
		)
	}

	if !isLocalDirEmpty(fc.tmpPath) && !fc.allowNonEmpty {
		log.Err("FileCache: config error %s directory is not empty", fc.tmpPath)
		return fmt.Errorf("config error in %s [%s]", fc.Name(), "temp directory not empty")
	}

	err = config.UnmarshalKey("allow-other", &fc.allowOther)
	if err != nil {
		log.Err("FileCache::Configure : config error [unable to obtain allow-other]")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), err.Error())
	}

	if fc.allowOther {
		fc.defaultPermission = common.DefaultAllowOtherPermissionBits
	} else {
		fc.defaultPermission = common.DefaultFilePermissionBits
	}

	// the cache policy measures usage when it starts, and reconciles it periodically
	fc.cacheSize = cache_size.NewTracker(reconcileUsageInterval, fc.tmpPath)
	cacheConfig := fc.GetPolicyConfig(conf)
	fc.policy = NewLRUPolicy(cacheConfig)
	if fc.policy == nil {
		log.Err("FileCache::Configure : failed to create cache eviction policy")
		return fmt.Errorf("config error in %s [%s]", fc.Name(), "failed to create cache policy")
	}

	fc.diskHighWaterMark = 0
	if fc.hardLimit && fc.maxCacheSizeMB != 0 {
		fc.diskHighWaterMark = fc.maxCacheSizeMB * MB
	}

	if config.IsSet(compName + ".schedule") {
		err = fc.configureScheduler()
		if err != nil {
			log.Err(
				"FileCache::Configure : Failed to parse schedule configuration [%s]",
				err.Error(),
			)
			return fmt.Errorf("config error in %s [invalid schedule format: %w]", fc.Name(), err)
		}
	}

	log.Crit(
		"FileCache::Configure : create-empty %t, cache-timeout %d, tmp-path %s, max-size-mb %d, high-mark %d, low-mark %d, refresh-sec %v, max-eviction %v, hard-limit %v, policy %s, allow-non-empty-temp %t, cleanup-on-start %t, policy-trace %t, offload-io %t, !block-offline-access %t, defaultPermission %v, diskHighWaterMark %v, maxCacheSize %v, mountPath %v, schedule-len %v",
		fc.createEmptyFile,
		int(fc.cacheTimeout),
		fc.tmpPath,
		int(fc.maxCacheSizeMB),
		int(cacheConfig.highThreshold),
		int(cacheConfig.lowThreshold),
		fc.refreshSec,
		cacheConfig.maxEviction,
		fc.hardLimit,
		conf.Policy,
		fc.allowNonEmpty,
		conf.CleanupOnStart,
		fc.policyTrace,
		fc.offloadIO,
		fc.offlineAccess,
		fc.defaultPermission,
		fc.diskHighWaterMark,
		fc.maxCacheSizeMB,
		fc.mountPath,
		len(fc.schedule),
	)

	return nil
}

func isNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}

// OnConfigChange : If component has registered, on config file change this method is called
func (fc *FileCache) OnConfigChange() {
	log.Trace("FileCache::OnConfigChange : %s", fc.Name())

	conf := FileCacheOptions{}
	err := config.UnmarshalKey(compName, &conf)
	if err != nil {
		log.Err("FileCache: config error [invalid config attributes]")
	}

	fc.createEmptyFile = conf.CreateEmptyFile
	fc.cacheTimeout = max(float64(conf.Timeout), minimumFileCacheTimeout)
	fc.policyTrace = conf.EnablePolicyTrace
	fc.offloadIO = conf.OffloadIO
	if conf.MaxSizeMB > 0 {
		fc.maxCacheSizeMB = conf.MaxSizeMB
	}
	_ = fc.policy.UpdateConfig(fc.GetPolicyConfig(conf))
}

func (fc *FileCache) GetPolicyConfig(conf FileCacheOptions) cachePolicyConfig {
	// A user provided value of 0 doesn't make sense for MaxEviction, HighThreshold or LowThreshold.
	if conf.MaxEviction == 0 {
		conf.MaxEviction = defaultMaxEviction
	}
	if conf.HighThreshold == 0 {
		conf.HighThreshold = defaultMaxThreshold
	}
	if conf.LowThreshold == 0 {
		conf.LowThreshold = defaultMinThreshold
	}

	cacheConfig := cachePolicyConfig{
		tmpPath:       fc.tmpPath,
		maxEviction:   conf.MaxEviction,
		highThreshold: float64(conf.HighThreshold),
		lowThreshold:  float64(conf.LowThreshold),
		cacheTimeout:  uint32(fc.cacheTimeout),
		maxSizeMB:     fc.maxCacheSizeMB,
		cacheSize:     fc.cacheSize,
		fileLocks:     fc.fileLocks,
		policyTrace:   conf.EnablePolicyTrace,
		pendingOps:    &fc.pendingOps,
	}

	return cacheConfig
}

func (fc *FileCache) StatFs() (*common.Statfs_t, bool, error) {

	statfs, populated, err := fc.NextComponent().StatFs()
	// TODO: handle offline errors
	if populated {
		// if we are offline, this will return EIO to the system
		// TODO: Is this the desired behavior?
		return statfs, populated, err
	}

	log.Trace("FileCache::StatFs")

	// cache_size = f_blocks * f_frsize/1024
	// cache_size - used = f_frsize * f_bavail/1024
	// cache_size - used = vfs.f_bfree * vfs.f_frsize / 1024
	// if cache size is set to 0 then we have the root mount usage
	maxCacheSize := fc.maxCacheSizeMB * MB
	if maxCacheSize == 0 {
		log.Err("FileCache::StatFs : Not responding to StatFs because max cache size is zero")
		return nil, false, nil
	}
	usage := float64(fc.cacheSize.Used())
	available := maxCacheSize - usage

	// how much space is available on the underlying file system?
	availableOnCacheFS, _, err := common.GetAvailFree(fc.tmpPath)
	if err != nil {
		log.Err(
			"FileCache::StatFs : Not responding to StatFs because GetAvailFree failed. Here's why: %v",
			err,
		)
		return nil, false, err
	}

	const blockSize = 4096

	stat := common.Statfs_t{
		Blocks:  uint64(maxCacheSize) / uint64(blockSize),
		Bavail:  uint64(max(0, available)) / uint64(blockSize),
		Bfree:   availableOnCacheFS / uint64(blockSize),
		Bsize:   blockSize,
		Ffree:   1e9,
		Files:   1e9,
		Frsize:  blockSize,
		Namemax: 255,
	}

	log.Debug(
		"FileCache::StatFs : responding with free=%d avail=%d blocks=%d (bsize=%d)",
		stat.Bfree,
		stat.Bavail,
		stat.Blocks,
		stat.Bsize,
	)
	return &stat, true, nil
}

// isLocalDirEmpty: Whether or not the local directory is empty.
func isLocalDirEmpty(path string) bool {
	f, _ := common.Open(path)
	defer f.Close()

	_, err := f.Readdirnames(1)
	return err == io.EOF
}

// validateObjectName rejects names that would resolve outside the cache directory.
// Only use this on object names (always '/'-separated), never on local OS paths.
func (fc *FileCache) validateObjectName(name string) error {
	if !common.IsValidObjectName(name) {
		return syscall.EINVAL
	}
	return nil
}

func (fc *FileCache) CreateDir(options internal.CreateDirOptions) error {
	log.Trace("FileCache::CreateDir : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::CreateDir : invalid path %s", options.Name)
		return err
	}

	// if offline access is disabled, just pass this call on to the attribute cache
	if !fc.offlineAccess {
		return fc.NextComponent().CreateDir(options)
	}

	localPath := filepath.Join(fc.tmpPath, options.Name)

	// Do not call nextComponent.CreateDir when we are offline.
	// Otherwise the attribute cache could go out of sync with the cloud.
	if fc.NextComponent().CloudConnected() {
		// we have a cloud connection, so it's safe to call the next component
		err := fc.NextComponent().CreateDir(options)
		if err == nil || errors.Is(err, os.ErrExist) {
			// creating the directory in cloud either worked, or it already exists
			// make sure the directory exists in local cache
			mkdirErr := os.MkdirAll(localPath, options.Mode.Perm())
			if mkdirErr != nil {
				log.Err(
					"FileCache::CreateDir : %s failed to create local directory. Here's why: %v",
					localPath,
					mkdirErr,
				)
			}
		}
		return err
	}

	// we are offline
	// check if the directory exists in cloud storage
	cloudStateKnown, inCloud, err := fc.checkCloud(options.Name)
	notInCloud := cloudStateKnown && !inCloud
	switch {
	case notInCloud:
		// the directory does not exist in the cloud, so we can create it locally
		err = os.Mkdir(localPath, options.Mode.Perm())
		if err != nil {
			// report and return the error, since it will rightly return EEXIST when needed, etc
			log.Err("FileCache::CreateDir : %s os.Mkdir failed. Here's why: %v", options.Name, err)
		} else {
			// record this directory to sync to cloud later
			// Note: the s3storage component can return success on CreateDir, even without a cloud connection.
			//  The thread that pushes local changes to the cloud will have to account for this
			//  to avoid creating an entry for this directory in the attribute cache,
			//  which would give us the false impression that the directory is in the cloud.
			flock := fc.fileLocks.Get(options.Name)
			flock.Lock()
			defer flock.Unlock()
			fc.addPendingOp(options.Name, pendingFlags{isDir: true})
			log.Info(
				"FileCache::CreateDir : %s created offline and queued for cloud sync",
				options.Name,
			)
		}
	case err != nil && !isOffline(err):
		// we seem to have regained our cloud connection, but GetAttr failed for some reason
		// log this and return the error from GetAttr as is
		log.Err("FileCache::CreateDir : %s GetAttr failed. Here's why: %v", options.Name, err)
	case errors.Is(err, &common.NoCachedDataError{}):
		// we are offline and we don't know whether the directory exists in cloud storage
		// block directory creation (to protect data consistency)
		log.Warn(
			"FileCache::CreateDir : %s might exist in cloud storage. Creation is blocked.",
			options.Name,
		)
	default:
		// the directory already exists in cloud storage
		// use distinct log messages for when the attribute cache entry is valid or expired
		if err == nil { // valid
			log.Warn("FileCache::CreateDir : %s already exists in cloud storage", options.Name)
		} else { // expired
			log.Warn(
				"FileCache::CreateDir : %s already exists in cloud storage (and we are offline)",
				options.Name,
			)
		}
		// return EEXIST
		err = os.ErrExist
	}
	return err
}

// DeleteDir: Delete empty directory
func (fc *FileCache) DeleteDir(options internal.DeleteDirOptions) error {
	log.Trace("FileCache::DeleteDir : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::DeleteDir : invalid path %s", options.Name)
		return err
	}

	lockName := internal.ExtendDirName(options.Name)
	offlineOkay := false
	flock := fc.fileLocks.Get(lockName)
	flock.Lock()
	defer flock.Unlock()

	// The libfuse component only calls DeleteDir on empty directories, so this directory must be empty
	err := fc.NextComponent().DeleteDir(options)
	// Allow safe offline access
	if isOffline(err) && fc.offlineAccess {
		if _, statErr := os.Stat(filepath.Join(fc.tmpPath, options.Name)); statErr == nil {
			log.Debug("FileCache::DeleteDir : %s local access allowed (offline)", options.Name)
			offlineOkay = true
		} else if cloudStateKnown, _, _ := fc.checkCloud(options.Name); cloudStateKnown {
			log.Debug("FileCache::DeleteDir : %s access allowed (offline)", options.Name)
			offlineOkay = true
		}
	}
	// delete locally
	if err == nil || offlineOkay {
		fc.policy.CachePurge(filepath.Join(fc.tmpPath, options.Name))
	} else {
		log.Err("FileCache::DeleteDir : %s . Here's why: %v", options.Name, err)
	}
	// record pending op
	if offlineOkay {
		fc.addPendingOp(options.Name, pendingFlags{isDir: true, isDeletion: true})
		return nil
	}

	return err
}

// StreamDir : Add local files to the list retrieved from storage container
func (fc *FileCache) StreamDir(
	options internal.StreamDirOptions,
) ([]*internal.ObjAttr, string, error) {
	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::StreamDir : invalid path %s", options.Name)
		return nil, "", err
	}

	// For stream directory, there are three different child path situations we have to potentially handle.
	// 1. Path in storage but not in local cache
	// 2. Path not in storage but in local cache (this could happen if we recently created the file [and are currently writing to it]) (also supports immutable containers)
	// 3. Path in storage and in local cache (this could result in dirty properties on the service if we recently wrote to the file)

	// To cover case 1, grab all entries from storage
	attrs, token, err := fc.NextComponent().StreamDir(options)
	if isOffline(err) && fc.offlineAccess && cachedData(err) {
		// we have a valid listing for offline access
		err = nil
	}
	if err != nil {
		return attrs, token, err
	}

	// Get files from local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	dirents, localErr := os.ReadDir(localPath)
	if localErr != nil && !isNotExist(localErr) {
		log.Err("FileCache::StreamDir : %s os.ReadDir failed [%v]", options.Name, localErr)
	}

	i := 0 // Index for cloud
	j := 0 // Index for local cache

	// Iterate through attributes from cloud and local cache, adding the elements in order alphabetically
	for i < len(attrs) && j < len(dirents) {
		attr := attrs[i]
		dirent := dirents[j]

		if attr.Name < dirent.Name() {
			i++
		} else if attr.Name > dirent.Name() {
			j++
		} else {
			// Case 3: Item is in both local cache and cloud
			if !attr.IsDir() {
				flock := fc.fileLocks.Get(attr.Path)
				flock.RLock()
				// use os.Stat instead of entry.Info() to be sure we get good info (with flock locked)
				info, err := os.Stat(
					filepath.Join(localPath, dirent.Name()),
				) // Grab local cache attributes
				flock.RUnlock()
				if err == nil {
					// attr is a pointer returned by NextComponent
					// modifying attr could corrupt cached directory listings
					// to update properties, we need to make a deep copy first
					newAttr := *attr
					newAttr.Mtime = info.ModTime()
					newAttr.Size = info.Size()
					attrs[i] = &newAttr
				}
			}
			i++
			j++
		}
	}

	// Case 2: handle files only in local cache.
	// prep page info
	var firstInPage, lastInPage string
	if len(attrs) > 0 {
		firstInPage = attrs[0].Name
		lastInPage = attrs[len(attrs)-1].Name
	}
	isFirstPage := options.Token == ""
	isLastPage := token == ""
	inListing := make(map[string]struct{}, len(attrs))
	for _, a := range attrs {
		inListing[a.Name] = struct{}{}
	}
	// iterate over local entries
	for _, entry := range dirents {
		name := entry.Name()
		// already covered by the listing
		if _, found := inListing[name]; found {
			continue
		}
		// we usually add case 2 entries to the last page
		addEntryToCurrentPage := token == ""
		// does this entry belong to another page?
		// does it exists in cloud storage?
		entryPath := common.JoinUnixFilepath(options.Name, name)
		cloudStateKnown, inCloud, _ := fc.checkCloud(entryPath)
		if cloudStateKnown && inCloud {
			// GetAttr says it exists in cloud, but it's not in the current page of the listing.
			// If it's in cloud, *should* it have been in the current page?
			belongsInPage := name < firstInPage && isFirstPage ||
				name > firstInPage && name < lastInPage ||
				name > lastInPage && isLastPage
			if belongsInPage {
				// Note: we check this to account for eventually consistency. If this entry was *just*
				// created, attr_cache cached its attributes on creation, and it's possible the cloud
				// listing just hasn't caught up yet. So, if it clearly belongs in this page, include it.
				log.Debug("FileCache::StreamDir : fixing eventual consistency for %s", entryPath)
				addEntryToCurrentPage = true
			} else {
				// if it doesn't belong in this page, assume it's handled by another page
				// in the tiny chance that eventual consistency makes us miss an entry between pages,
				// the listing will just have to miss the entry. Avoiding that requires heroics.
				continue
			}
		}
		if addEntryToCurrentPage {
			// get the lock on the file, to allow any pending operation to complete
			flock := fc.fileLocks.Get(entryPath)
			flock.RLock()
			// use os.Stat instead of entry.Info() to be sure we get good info (with flock locked)
			info, err := os.Stat(
				filepath.Join(localPath, entry.Name()),
			) // Grab local cache attributes
			flock.RUnlock()
			if err == nil {
				// Case 2 (file only in local cache) so create a new attributes and add them to the storage attributes
				log.Debug("FileCache::StreamDir : serving %s from local cache", entryPath)
				attrs = append(attrs, internal.NewLocalObjAttr(entryPath, info))
			}
		}
	}
	// values should be returned in ascending order by key, without duplicates
	// sort
	slices.SortFunc[[]*internal.ObjAttr, *internal.ObjAttr](
		attrs,
		func(a, b *internal.ObjAttr) int {
			return strings.Compare(a.Path, b.Path)
		},
	)
	// remove duplicates
	attrs = slices.CompactFunc[[]*internal.ObjAttr, *internal.ObjAttr](
		attrs,
		func(a, b *internal.ObjAttr) bool {
			return a.Path == b.Path
		},
	)
	return attrs, token, err
}

// IsDirEmpty: Whether or not the directory is empty
func (fc *FileCache) IsDirEmpty(options internal.IsDirEmptyOptions) bool {
	log.Trace("FileCache::IsDirEmpty : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		// Fail safe: "not empty" stops callers from deleting. libfuse rejects such names first.
		log.Err("FileCache::IsDirEmpty : invalid path %s", options.Name)
		return false
	}

	// Check if directory is empty at remote
	emptyAtRemote := fc.NextComponent().IsDirEmpty(options)
	connected := fc.NextComponent().CloudConnected()
	if !emptyAtRemote && connected {
		log.Debug("FileCache::IsDirEmpty : %s is not empty at remote", options.Name)
		return emptyAtRemote
	}

	// we need to check for the local directory
	// While checking local directory we need to ensure that we delete all empty directories and then
	// return the result.
	emptyAfterCleanup, err := fc.deleteEmptyDirs(internal.DeleteDirOptions(options))
	if err != nil {
		log.Debug(
			"FileCache::IsDirEmpty : %s failed to delete empty directories [%s]",
			options.Name,
			err.Error(),
		)
		return false
	}
	// if the directory is not empty locally after cleanup, return false
	// if we are connected, then the emptyAtRemote is reliable
	if !emptyAfterCleanup || connected {
		return emptyAfterCleanup && emptyAtRemote
	}
	// we are offline - is access allowed?
	if !fc.offlineAccess {
		log.Err("FileCache::IsDirEmpty : %s blocking offline access", options.Name)
		return false
	}
	// offline access is allowed - pull directory contents from attribute cache
	sdOptions := internal.StreamDirOptions{Name: options.Name, Count: 1}
	attrs, _, err := fc.NextComponent().StreamDir(sdOptions)
	if !cachedData(err) {
		log.Err("FileCache::IsDirEmpty : %s no attribute cache data (offline)", options.Name)
		return false
	}
	if len(attrs) > 0 {
		log.Debug("FileCache::IsDirEmpty : %s not empty in attribute cache (offline)", options.Name)
		return false
	}
	// attribute cache has no entries for this directory, but we need to check if it has a complete listing
	// call GetAttr with a bogus random file name to see if the attribute cache listing is complete
	// this is janky, but it improves offline access while preserving a simple IsDirEmpty interface
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	bogusFilename := common.JoinUnixFilepath(options.Name, base64.URLEncoding.EncodeToString(b))
	_, err = fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: bogusFilename})
	if isOffline(err) && isNotExist(err) {
		log.Info("FileCache::IsDirEmpty : %s proven empty using heroics (offline)", options.Name)
		return true
	}

	return false
}

// DeleteEmptyDirs: delete empty directories in local cache, return error if directory is not empty
func (fc *FileCache) deleteEmptyDirs(options internal.DeleteDirOptions) (bool, error) {
	localPath := filepath.Join(fc.tmpPath, options.Name)

	log.Trace("FileCache::DeleteEmptyDirs : %s", localPath)

	entries, err := os.ReadDir(localPath)
	if err != nil {
		if err == syscall.ENOENT || isNotExist(err) {
			return true, nil
		}

		log.Debug(
			"FileCache::DeleteEmptyDirs : Unable to read directory %s [%s]",
			localPath,
			err.Error(),
		)
		return false, err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			val, err := fc.deleteEmptyDirs(internal.DeleteDirOptions{
				Name: filepath.Join(options.Name, entry.Name()),
			})
			if err != nil {
				log.Err(
					"FileCache::deleteEmptyDirs : Unable to delete directory %s [%s]",
					localPath,
					err.Error(),
				)
				return val, err
			}
		} else {
			log.Err(
				"FileCache::deleteEmptyDirs : Directory %s is not empty, contains file %s",
				localPath,
				entry.Name(),
			)
			return false, fmt.Errorf(
				"unable to delete directory %s, contains file %s",
				localPath,
				entry.Name(),
			)
		}
	}

	if !strings.EqualFold(fc.tmpPath, localPath) {
		err = os.Remove(localPath)
		if err != nil {
			return false, err
		}
	}

	return true, nil
}

// RenameDir: Recursively move the source directory
func (fc *FileCache) RenameDir(options internal.RenameDirOptions) error {
	log.Trace("FileCache::RenameDir : src=%s, dst=%s", options.Src, options.Dst)

	if err := fc.validateObjectName(options.Src); err != nil {
		log.Err("FileCache::RenameDir : invalid src path %s", options.Src)
		return err
	}
	if err := fc.validateObjectName(options.Dst); err != nil {
		log.Err("FileCache::RenameDir : invalid dst path %s", options.Dst)
		return err
	}

	// first we need to lock all the files involved
	// get a list of source objects form both cloud and cache
	// cloud
	var cloudObjects []string
	cloudObjects, err := fc.listCloudObjects(options.Src)
	if err != nil {
		log.Err(
			"FileCache::RenameDir : %s listCloudObjects failed. Here's why: %v",
			options.Src,
			err,
		)
		return err
	}
	// cache
	var localObjects []string
	localObjects, err = fc.listCachedObjects(options.Src)
	if err != nil {
		log.Err(
			"FileCache::RenameDir : %s listCachedObjects failed. Here's why: %v",
			options.Src,
			err,
		)
		return err
	}
	// combine the lists
	srcObjects := combineLists(cloudObjects, localObjects)
	// add destinations
	var dstObjects []string
	for _, srcName := range srcObjects {
		dstName := strings.Replace(srcName, options.Src, options.Dst, 1)
		dstObjects = append(dstObjects, dstName)
	}
	// combine sources and destinations
	objectNames := combineLists(srcObjects, dstObjects)

	// acquire a file lock on each entry (and defer unlock)
	flocks := make([]*common.LockMapItem, 0, len(objectNames))
	for _, objectName := range objectNames {
		flock := fc.fileLocks.Get(objectName)
		flocks = append(flocks, flock)
		flock.Lock()
	}
	defer unlockAll(flocks)

	// rename the directory in the cloud
	err = fc.NextComponent().RenameDir(options)
	// if we are offline and offline access is enabled, allow fully cached local directories to be renamed
	// we restrict renames to cached data to keep semantics simple (pending ops are only create or delete)
	if isOffline(err) && fc.offlineAccess && isSubset(cloudObjects, localObjects) {
		log.Warn(
			"FileCache::RenameDir : %s -> %s Cloud is unreachable. Proceeding with offline rename.",
			options.Src,
			options.Dst,
		)
	} else if err != nil {
		log.Err(
			"FileCache::RenameDir : %s -> %s Cloud rename failed. Here's why: %v",
			options.Src,
			options.Dst,
			err,
		)
		return err
	}

	// move the files in local storage
	localSrcPath := filepath.Join(fc.tmpPath, options.Src)
	localDstPath := filepath.Join(fc.tmpPath, options.Dst)
	// WalkDir goes through the tree in lexical order so 'dir' always comes before 'dir/file'
	var directoriesToPurge []string
	_ = filepath.WalkDir(localSrcPath, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d != nil {
			newPath := strings.Replace(path, localSrcPath, localDstPath, 1)
			if !d.IsDir() {
				log.Debug("FileCache::RenameDir : Renaming local file %s -> %s", path, newPath)
				// get object names and locks
				srcName := fc.getObjectName(path)
				dstName := fc.getObjectName(newPath)
				sflock := fc.fileLocks.Get(srcName)
				dflock := fc.fileLocks.Get(dstName)
				_ = fc.renameLocalFile(srcName, dstName, sflock, dflock, false)
			} else {
				log.Debug("FileCache::RenameDir : Creating local destination directory %s", newPath)
				// create the new directory
				//nolint:gosec // G122: newPath is from filepath.WalkDir callback, safe for operations within WalkDir
				mkdirErr := os.MkdirAll(newPath, fc.defaultPermission)
				if mkdirErr != nil {
					// log any error but do nothing about it
					log.Warn(
						"FileCache::RenameDir : Failed to created directory %s. Here's why: %v",
						newPath,
						mkdirErr,
					)
				}
				// remember to delete the src directory later (after its contents are deleted)
				directoriesToPurge = append(directoriesToPurge, path)
				// update pending cloud ops
				fc.renamePendingOp(
					fc.getObjectName(path),
					fc.getObjectName(newPath),
				)
			}
		} else {
			// stat(localPath) failed. err is the one returned by stat
			// documentation: https://pkg.go.dev/io/fs#WalkDirFunc
			if isNotExist(err) {
				// none of the files that were moved actually exist in local storage
				log.Info("FileCache::RenameDir : %s does not exist in local cache.", options.Src)
			} else if err != nil {
				log.Warn("FileCache::RenameDir : %s stat err [%v].", options.Src, err)
			}
		}
		return nil
	})

	// clean up leftover source directories in reverse order
	for _, d := range slices.Backward(directoriesToPurge) {
		log.Debug("FileCache::RenameDir : Removing local directory %s", d)
		fc.policy.CachePurge(d)
	}

	// update any lazy open handles (which are not in the local listing)
	for _, srcName := range cloudObjects {
		dstName := strings.Replace(srcName, options.Src, options.Dst, 1)
		// get locks
		sflock := fc.fileLocks.Get(srcName)
		dflock := fc.fileLocks.Get(dstName)
		// update any remaining open handles
		fc.renameOpenHandles(srcName, dstName, sflock, dflock)
	}

	return nil
}

// recursively list all objects in the container at the given prefix / directory
func (fc *FileCache) listCloudObjects(prefix string) (objectNames []string, err error) {
	var done bool
	var token string
	for !done {
		var attrSlice []*internal.ObjAttr
		attrSlice, token, err = fc.NextComponent().
			StreamDir(internal.StreamDirOptions{Name: prefix, Token: token})
		if offlineDataAvailable(err) && fc.offlineAccess {
			err = nil
		} else if err != nil {
			return
		}
		// collect the object names
		for _, attr := range slices.Backward(attrSlice) {

			if !attr.IsDir() {
				objectNames = append(objectNames, attr.Path)
			} else {
				// recurse!
				var subdirObjectNames []string
				subdirObjectNames, err = fc.listCloudObjects(attr.Path)
				if err != nil {
					return
				}
				objectNames = append(objectNames, subdirObjectNames...)
			}
		}
		done = token == ""
	}
	sort.Strings(objectNames)
	return
}

// recursively list all files in the directory
func (fc *FileCache) listCachedObjects(directory string) (objectNames []string, err error) {
	localDirPath := filepath.Join(fc.tmpPath, directory)
	walkDirErr := filepath.WalkDir(localDirPath, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d != nil {
			if !d.IsDir() {
				objectName := fc.getObjectName(path)
				objectNames = append(objectNames, objectName)
			}
		} else {
			// stat(localPath) failed. err is the one returned by stat
			// documentation: https://pkg.go.dev/io/fs#WalkDirFunc
			if isNotExist(err) {
				// none of the files that were moved actually exist in local storage
				log.Info("FileCache::listObjects : %s does not exist in local cache.", directory)
			} else if err != nil {
				log.Warn("FileCache::listObjects : %s stat err [%v].", directory, err)
			}
		}
		return nil
	})
	if walkDirErr != nil && !isNotExist(walkDirErr) {
		err = walkDirErr
	}
	sort.Strings(objectNames)
	return
}

func combineLists(listA, listB []string) []string {
	// since both lists are sorted, we can combine the two lists using a double-indexed for loop
	var combinedList []string
	i := 0 // Index for listA
	j := 0 // Index for listB
	// Iterate through both lists, adding entries in order
	for i < len(listA) && j < len(listB) {
		itemA := listA[i]
		itemB := listB[j]
		if itemA < itemB {
			combinedList = append(combinedList, itemA)
			i++
		} else if itemA > itemB {
			combinedList = append(combinedList, itemB)
			j++
		} else {
			// the items are the same - just add one
			combinedList = append(combinedList, itemA)
			i++
			j++
		}
	}

	return combinedList
}

func isSubset(subset, superset []string) bool {
	// since both lists are sorted, we can walk the two lists using a double-indexed for loop
	i := 0 // Index for subset
	j := 0 // Index for superset
	// Iterate through both lists, adding entries in order
	for i < len(subset) && j < len(superset) {
		itemA := subset[i]
		itemB := superset[j]
		if itemA < itemB {
			// superset is ahead of subset - itemA is not a superset member
			// so subset is not contained in superset
			return false
		} else if itemA > itemB {
			// superset is behind subset - advance superset index
			j++
		} else {
			// match found - move to next subset item
			i++
			j++
		}
	}

	return true
}

func (fc *FileCache) getObjectName(localPath string) string {
	relPath, err := filepath.Rel(fc.tmpPath, localPath)
	if err != nil {
		relPath = strings.TrimPrefix(localPath, fc.tmpPath+string(filepath.Separator))
		log.Warn(
			"FileCache::getObjectName : filepath.Rel failed on path %s [%v]. Using TrimPrefix: %s",
			localPath,
			err,
			relPath,
		)
	}
	return common.NormalizeObjectName(relPath)
}

func unlockAll(flocks []*common.LockMapItem) {
	for _, flock := range flocks {
		flock.Unlock()
	}
}

// cacheFileMode returns the mode to use for a local cache file. On platforms
// without POSIX modes the caller's mode is meaningless and may leave the file
// read-only, so the cache default is used instead.
func (fc *FileCache) cacheFileMode(mode os.FileMode) os.FileMode {
	if runtime.GOOS == "windows" {
		return fc.defaultPermission
	}
	return mode
}

// clearCacheFileReadOnly drops the read-only attribute that older Windows builds
// left on cache files, which blocks writes, truncates and replacing renames.
// Reports whether the caller should retry. Where modes are real, so is the error.
func (fc *FileCache) clearCacheFileReadOnly(path string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	if err := os.Chmod(path, fc.defaultPermission); err != nil {
		log.Warn("FileCache::clearCacheFileReadOnly : %s failed [%v]", path, err)
		return false
	}
	log.Info("FileCache::clearCacheFileReadOnly : cleared read-only on %s", path)
	return true
}

// openCacheFile opens a file in the local cache, recovering from a stale read-only
// attribute if that is what blocked the open.
func (fc *FileCache) openCacheFile(
	path string,
	flags int,
	mode os.FileMode,
) (*os.File, error) {
	f, err := common.OpenFile(path, flags, mode)
	if os.IsPermission(err) && fc.clearCacheFileReadOnly(path) {
		f, err = common.OpenFile(path, flags, mode)
	}
	return f, err
}

// CreateFile: Create the file in local cache.
func (fc *FileCache) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::CreateFile")()
	log.Trace("FileCache::CreateFile : name=%s, mode=%d", options.Name, options.Mode)
	var offline bool

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::CreateFile : invalid path %s", options.Name)
		return nil, err
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	// createEmptyFile was added to optionally support immutable containers. If customers do not care about immutability they can set this to true.
	if fc.createEmptyFile {
		newF, err := fc.NextComponent().CreateFile(options)
		if err == nil {
			newF.GetFileObject().Close()
		}
		// are we offline?
		if isOffline(err) && fc.offlineAccess {
			// remember that we're offline
			offline = true
			// clear the error
			err = nil
		}
		if err != nil {
			log.Err("FileCache::CreateFile : Failed to create file %s", options.Name)
			return nil, err
		}
	}

	// block offline access when disabled or risky
	if !fc.NextComponent().CloudConnected() {
		if !fc.offlineAccess {
			log.Err("FileCache::CreateFile : %s failed (offline access disabled)", options.Name)
			return nil, &common.CloudUnreachableError{}
		}
		// if the file is not in the cache and the cloud state is unknown, block access
		if _, err := os.Stat(filepath.Join(fc.tmpPath, options.Name)); err != nil {
			if cloudStateKnown, _, _ := fc.checkCloud(options.Name); !cloudStateKnown {
				log.Err("FileCache::CreateFile : %s failed (no offline metadata)", options.Name)
				return nil, common.NewNoCachedDataError(&common.CloudUnreachableError{})
			}
		}
		offline = true
	}

	// Create the file in local cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	fc.policy.CacheValid(localPath)

	err := os.MkdirAll(filepath.Dir(localPath), fc.defaultPermission)
	if err != nil {
		log.Err(
			"FileCache::CreateFile : unable to create local directory %s [%s]",
			options.Name,
			err.Error(),
		)
		return nil, err
	}

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	oldSize := cachedSize(localPath)
	f, err := fc.openCacheFile(
		localPath,
		os.O_RDWR|os.O_CREATE|os.O_TRUNC,
		fc.cacheFileMode(options.Mode),
	)
	if err != nil {
		log.Err(
			"FileCache::CreateFile : error opening local file %s [%s]",
			options.Name,
			err.Error(),
		)
		return nil, err
	}
	fc.cacheSize.Add(-oldSize)
	// The user might change permissions WHILE creating the file therefore we need to account for that
	if runtime.GOOS != "windows" && options.Mode != common.DefaultFilePermissionBits {
		fc.missedChmodList.LoadOrStore(options.Name, true)
	}

	// Increment the handle count in this lock item as there is one handle open for this now
	flock.Inc()

	handle := handlemap.NewHandle(options.Name)
	handle.UnixFD = uint64(f.Fd())

	if !fc.offloadIO {
		handle.Flags.Set(handlemap.HandleFlagCached)
	}
	log.Info("FileCache::CreateFile : file=%s, fd=%d", options.Name, f.Fd())

	handle.SetFileObject(f)

	// If an empty file is created in cloud storage then there is no need to upload if FlushFile is called immediately after CreateFile.
	if !fc.createEmptyFile {
		handle.SetDirty(fc.fileLocks)
	}

	// update state
	flock.LazyOpen = false

	// if we're offline, record this operation as pending
	if offline {
		fc.addPendingOp(options.Name, pendingFlags{})
	}

	return handle, nil
}

// resolveCloudNotFoundError handles the case where cloud storage returns "not found"
// but the file may exist in the local cache (not yet flushed to cloud).
//
// This occurs when createEmptyFile is false: files are created locally first,
// then uploaded on close/flush. During this window, cloud operations will return 404.
//
// Returns:
//   - nil if the file exists locally and canRetryOnClose is true
//   - ENOENT if the file doesn't exist in cloud or local cache
//   - EIO if the file exists locally but canRetryOnClose is false
//   - the original error unchanged for non-404 errors or offline errors
func (fc *FileCache) resolveCloudNotFoundError(
	path string,
	err error,
	method string,
	canRetryOnClose bool,
) error {
	// Only handle cloud "not found" errors (skip offline or other errors)
	if isOffline(err) || !isNotExist(err) {
		return err
	}

	log.Debug("FileCache::%s : %s does not exist in cloud storage", method, path)

	// When createEmptyFile is true, cloud 404 means file truly doesn't exist
	if fc.createEmptyFile {
		return err
	}

	// Check if file exists in local cache (pending upload)
	localPath := filepath.Join(fc.tmpPath, path)
	if _, statErr := os.Stat(localPath); isNotExist(statErr) {
		log.Err("FileCache::%s : %s does not exist in local cache", method, path)
		return syscall.ENOENT
	}

	// File exists locally but not in cloud - it's pending upload
	if canRetryOnClose {
		log.Info("FileCache::%s : %s pending upload, cloud will be updated on close", method, path)
		return nil
	}

	log.Err("FileCache::%s : %s pending upload, operation cannot be retried", method, path)
	return syscall.EIO
}

func (fc *FileCache) DeleteFile(options internal.DeleteFileOptions) error {
	log.Trace("FileCache::DeleteFile : name=%s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::DeleteFile : invalid path %s", options.Name)
		return err
	}

	localPath := filepath.Join(fc.tmpPath, options.Name)
	offlineOkay := false
	_, hadPendingOp := fc.pendingOps.Load(options.Name)

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	err := fc.NextComponent().DeleteFile(options)
	err = fc.resolveCloudNotFoundError(options.Name, err, "DeleteFile", true)
	if isOffline(err) && fc.offlineAccess {
		// we are offline, so handle deletion locally
		offlineOkay = true
	}
	if err != nil && !offlineOkay {
		log.Err("FileCache::DeleteFile : %s deletion failed. Here's why:  %v", options.Name, err)
		return err
	}

	// delete file from cache
	fc.policy.CachePurge(localPath)

	// update file state
	flock.LazyOpen = false
	// update pending ops:
	// - offline delete must be deferred
	// - deleting a file that already has a deferred op must convert it to deletion
	if offlineOkay || hadPendingOp {
		fc.addPendingOp(options.Name, pendingFlags{isDeletion: true})
	}

	return nil
}

func openCompleted(handle *handlemap.Handle) bool {
	handle.Lock()
	defer handle.Unlock()
	_, found := handle.GetValue("openFileOptions")
	return !found
}

// flock must already be locked before calling this function
func (fc *FileCache) openFileInternal(handle *handlemap.Handle, flock *common.LockMapItem) error {
	log.Trace("FileCache::openFileInternal : name=%s", handle.Path)

	handle.Lock()
	defer handle.Unlock()

	//extract flags and mode out of the value from handle
	var flags int
	var fMode fs.FileMode
	val, found := handle.GetValue("openFileOptions")
	if !found {
		return nil
	}
	fileOptions := val.(openFileOptions)
	flags = fileOptions.flags
	fMode = fc.cacheFileMode(fileOptions.fMode)
	overwrite := flags&os.O_TRUNC != 0
	create := flags&os.O_CREATE != 0

	localPath := filepath.Join(fc.tmpPath, handle.Path)

	fc.policy.CacheValid(localPath)
	downloadRequired, fileExists, attr, _ := fc.isDownloadRequired(localPath, handle.Path, flock)

	// handle offline cases
	if !fc.NextComponent().CloudConnected() {
		if !fc.offlineAccess {
			// offline access is not allowed
			if !overwrite && downloadRequired {
				// data is unavailable - do not open the file
				log.Err("FileCache::OpenFile : %s can't download data (offline)", handle.Path)
				return &common.CloudUnreachableError{}
			} else {
				// the cloud was connected when open was called,
				// so try to fulfill the contract by allowing local access
				// if the connection is not reestablished, flush and close will fail,
				// 	but at least the data will be on disk
				log.Err("FileCache::OpenFile : %s Using local file (offline)", handle.Path)
			}
		} else if !fileExists && !overwrite {
			// data is unavailable - do not open the file
			log.Err("FileCache::OpenFile : %s data unavailable (offline)", handle.Path)
			return &common.CloudUnreachableError{}
		}
	}

	if downloadRequired || overwrite {
		log.Debug("FileCache::openFileInternal : Need to download %s", handle.Path)

		// Create the folder if it doesn't already exist.
		err := os.MkdirAll(filepath.Dir(localPath), fc.defaultPermission)
		if err != nil {
			log.Err(
				"FileCache::openFileInternal : error creating directory structure for file %s [%s]",
				handle.Path,
				err.Error(),
			)
			return err
		}

		// Open a download handle (this truncates any existing cached copy)
		oldSize := cachedSize(localPath)
		downloadHandle, err := fc.openCacheFile(localPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, fMode)
		if err != nil {
			log.Err("FileCache::openFileInternal : %s open dl handle failed [%v]", handle.Path, err)
			return err
		}
		fc.cacheSize.Add(-oldSize)

		// download
		if attr != nil && !overwrite {
			// Download/Copy the file from storage to the local file.
			// We pass a count of 0 to get the entire object
			dlErr := fc.NextComponent().CopyToFile(
				internal.CopyToFileOptions{
					Name:   handle.Path,
					Offset: 0,
					Count:  0,
					File:   downloadHandle,
				})
			if dlErr != nil {
				// File was created locally and now download has failed so we need to delete it back from local cache
				log.Err("FileCache::openFileInternal : %s download failed [%v]", handle.Path, dlErr)
				_ = downloadHandle.Close()
				err = os.Remove(localPath)
				if err != nil {
					log.Err("FileCache::openFileInternal : %s delete failed [%v]", localPath, err)
				}
				return dlErr
			}
		}

		// Update the last download time of this file
		flock.SetDownloadTime()
		if info, statErr := downloadHandle.Stat(); statErr == nil {
			fc.cacheSize.Add(info.Size())
		}
		downloadHandle.Close()
		log.Debug("FileCache::openFileInternal : %s download complete", handle.Path)

		// After downloading the file, update the modified times and mode of the file.
		// Only set permissions when creating a new file (O_CREATE flag is set)
		if create {
			fileMode := fc.defaultPermission
			if runtime.GOOS != "windows" && attr != nil && !attr.IsModeDefault() {
				fileMode = attr.Mode
			}

			// If user has selected some non default mode in config then every local file shall be created with that mode only
			err = os.Chmod(localPath, fileMode)
			if err != nil {
				log.Err(
					"FileCache::openFileInternal : Failed to change mode of file %s [%s]",
					handle.Path,
					err.Error(),
				)
			}
		}

		// TODO: When chown is supported should we update that?

		// set date
		if attr != nil {
			// chtimes shall be the last api otherwise calling chmod/chown will update the last change time
			err = os.Chtimes(localPath, attr.Atime, attr.Mtime)
			if err != nil {
				log.Err(
					"FileCache::openFileInternal : Failed to change times of file %s [%s]",
					handle.Path,
					err.Error(),
				)
			}
		}
	} // end: create & download file

	fileCacheStatsCollector.UpdateStats(stats_manager.Increment, dlFiles, (int64)(1))

	// Open the file and grab a shared lock to prevent deletion by the cache policy.
	f, err := fc.openCacheFile(localPath, flags, fMode)
	if err != nil {
		log.Err(
			"FileCache::openFileInternal : error opening cached file %s [%s]",
			handle.Path,
			err.Error(),
		)
		return err
	}

	if flags&os.O_TRUNC != 0 {
		// handle is already locked
		handle.SetDirtyLocked(fc.fileLocks)
	}

	inf, err := f.Stat()
	if err == nil {
		handle.Size = inf.Size()
	}

	handle.UnixFD = uint64(f.Fd())
	handle.SetFileObject(f)
	// libfuse reads the file object directly once the handle is marked Cached, so set it first
	if !fc.offloadIO {
		handle.Flags.Set(handlemap.HandleFlagCached)
	}

	log.Info("FileCache::openFileInternal : file=%s, fd=%d", handle.Path, f.Fd())

	//set boolean in isDownloadNeeded value to signal that the file has been downloaded
	handle.RemoveValue("openFileOptions")
	// update file state
	flock.LazyOpen = false

	return nil
}

// OpenFile: Makes the file available in the local cache for further file operations.
func (fc *FileCache) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	log.Trace(
		"FileCache::OpenFile : name=%s, flags=%d, mode=%s",
		options.Name,
		options.Flags,
		options.Mode,
	)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::OpenFile : invalid path %s", options.Name)
		return nil, err
	}

	// get the file lock
	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	localPath := filepath.Join(fc.tmpPath, options.Name)
	downloadRequired, _, cloudAttr, err := fc.isDownloadRequired(localPath, options.Name, flock)
	cloudConnected := fc.NextComponent().CloudConnected()

	// block offline open calls when offline access is disabled
	if !cloudConnected && !fc.offlineAccess {
		log.Err("FileCache::OpenFile : %s Offline access is disabled", options.Name)
		return nil, &common.CloudUnreachableError{}
	}

	// return err in case of authorization permission mismatch
	if err != nil && err == syscall.EACCES {
		return nil, err
	}

	// check cache size hard limit
	if cloudAttr != nil &&
		fc.exceedsHardLimit(int64(cloudAttr.Size)-cachedSize(localPath), options.Name, "OpenFile") {
		return nil, syscall.ENOSPC
	}

	// create handle and record openFileOptions for later
	handle := handlemap.NewHandle(options.Name)
	handle.SetValue("openFileOptions", openFileOptions{flags: options.Flags, fMode: options.Mode})
	if options.Flags&os.O_APPEND != 0 {
		handle.Flags.Set(handlemap.HandleOpenedAppend)
	}

	// will opening the file require downloading it?
	openOverwrites := options.Flags&os.O_TRUNC != 0
	if !downloadRequired || openOverwrites || !cloudConnected {
		// use the local file to complete the open operation now
		// flock is already locked, as required by openFileInternal
		if openErr := fc.openFileInternal(handle, flock); openErr != nil {
			return nil, openErr
		}
	} else {
		// use a lazy open algorithm to avoid downloading unnecessarily (do nothing for now)
		// update file state
		flock.LazyOpen = true
	}

	// increment the handle count
	flock.Inc()

	return handle, nil
}

// cachedSize returns the size of the cached file at localPath, or zero if there is none.
func cachedSize(localPath string) int64 {
	if info, err := os.Stat(localPath); err == nil && info.Mode().IsRegular() {
		return info.Size()
	}
	return 0
}

// exceedsHardLimit reports whether growing the cache by additionalSpace bytes would break the hard limit.
// It uses the tracked cache usage, so it is cheap enough to call on every write.
func (fc *FileCache) exceedsHardLimit(additionalSpace int64, name string, requestType string) bool {
	// this is only relevant if there is a hard limit
	if fc.diskHighWaterMark == 0 || additionalSpace <= 0 {
		return false
	}
	// check if we are running out of space
	// Add a buffer to the high water mark to account for any small discrepancies in usage calculations
	if float64(fc.cacheSize.Used()+additionalSpace) > (fc.diskHighWaterMark + 4096) {
		log.Err(
			"FileCache::exceedsHardLimit : %s %s failed - cache size hard limit reached (%f MB)",
			name,
			requestType,
			fc.maxCacheSizeMB,
		)
		return true
	}

	return false
}

// flock must already be locked before calling this function
func (fc *FileCache) isDownloadRequired(
	localPath string,
	objectPath string,
	flock *common.LockMapItem,
) (bool, bool, *internal.ObjAttr, error) {
	cached := false
	downloadRequired := false
	lmt := time.Time{}

	// check if the file exists locally
	info, statErr := os.Stat(localPath)
	if statErr == nil {
		// The file does not need to be downloaded as long as it is in the cache policy
		fileInPolicyCache := fc.policy.IsCached(localPath)
		if fileInPolicyCache {
			cached = true
		} else {
			log.Warn(
				"FileCache::isDownloadRequired : %s exists but is not present in local cache policy",
				localPath,
			)
		}
		// gather stat details
		lmt = info.ModTime()
	} else if isNotExist(statErr) {
		// The file does not exist in the local cache so it needs to be downloaded
		log.Debug("FileCache::isDownloadRequired : %s not present in local cache", localPath)
	} else {
		// Catch all, the file needs to be downloaded
		log.Debug(
			"FileCache::isDownloadRequired : error calling stat %s [%s]",
			localPath,
			statErr.Error(),
		)
	}

	// check if the file is due for a refresh from cloud storage
	refreshTimerExpired := fc.refreshSec != 0 &&
		time.Since(flock.DownloadTime()) > time.Duration(fc.refreshSec)*time.Second

	// get cloud attributes
	cloudAttr, err := fc.NextComponent().GetAttr(internal.GetAttrOptions{Name: objectPath})
	if cloudAttr == nil && !isNotExist(err) {
		log.Err("FileCache::isDownloadRequired : %s GetAttr failed [%v]", objectPath, err)
	}

	// if no data is cached, and there is (or might be) data in cloud storage, download it
	if !cached && !isNotExist(err) {
		downloadRequired = true
	}

	// check refresh timer
	if cached && refreshTimerExpired && cloudAttr != nil {
		// File is not expired, but the user has configured a refresh timer, which has expired.
		// before deciding to honor the refresh timer, check for exceptions:
		switch {
		// Don't refresh unless the cloud copy is newer
		case !cloudAttr.Mtime.After(lmt) && info.Size() == cloudAttr.Size:
			log.Info(
				"FileCache::isDownloadRequired : %s Cloud data is not latest, skip redownload [A-%v : L-%v]",
				objectPath,
				cloudAttr.Mtime,
				lmt,
			)
		// Is the local file open?
		case flock.Count() > 0 && !flock.LazyOpen:
			log.Info(
				"FileCache::isDownloadRequired : %s Need to re-download latest data, but skipping as handle is already open",
				objectPath,
			)
		case !fc.NextComponent().CloudConnected():
			log.Info(
				"FileCache::isDownloadRequired : %s Need to re-download, but skipping as cloud is not connected",
				objectPath,
			)
		default:
			log.Info(
				"FileCache::isDownloadRequired : %s File is modified in container, so forcing redownload [A-%v : L-%v] [A-%v : L-%v]",
				objectPath,
				cloudAttr.Mtime,
				lmt,
				cloudAttr.Size,
				info.Size(),
			)
			downloadRequired = true
		}

		if !downloadRequired {
			// As we have decided to continue using old file, we reset the timer to check again after refresh time interval
			flock.SetDownloadTime()
		}
	}

	return downloadRequired, cached, cloudAttr, err
}

// ReleaseFile: Flush the file and invalidate it from the cache.
func (fc *FileCache) ReleaseFile(options internal.ReleaseFileOptions) error {
	// Lock the file so that while close is in progress no one can open the file again
	flock := fc.fileLocks.Get(options.Handle.Path)
	flock.Lock()

	// Async close is called so schedule the upload and return here
	fc.fileCloseOpt.Add(1)

	if !fc.lazyWrite {
		// Sync close is called so wait till the upload completes
		return fc.releaseFileInternal(options, flock)
	}

	go fc.releaseFileInternal(options, flock) //nolint
	return nil
}

// flock must already be locked before calling this function
func (fc *FileCache) releaseFileInternal(
	options internal.ReleaseFileOptions,
	flock *common.LockMapItem,
) error {
	log.Trace(
		"FileCache::releaseFileInternal : name=%s, handle=%d",
		options.Handle.Path,
		options.Handle.ID,
	)

	// Lock is acquired by ReleaseFile, at end of this method we need to unlock
	// If its async call file shall be locked till the upload completes.
	defer flock.Unlock()
	defer fc.fileCloseOpt.Done()

	// if file has not been interactively read or written to by end user, then there is no cached file to close.
	_, noCachedHandle := options.Handle.GetValue("openFileOptions")

	var err error
	if !noCachedHandle {
		// update the cache policy
		_ = fc.FileUsed(options.Handle.Path)
		// upload (flock is already locked)
		flushOptions := internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true}
		err = fc.flushFileCloud(flushOptions)
		// the host owns capacity, so ENOSPC isn't retried behind its back
		if err != nil && !errors.Is(err, syscall.ENOSPC) {
			// the handle can't carry the retry past close, so the queue must (this also blocks eviction)
			log.Warn(
				"FileCache::releaseFileInternal : %s upload queued for retry",
				options.Handle.Path,
			)
			fc.addPendingOp(options.Handle.Path, pendingFlags{})
		}
		// clears the flag if the upload failed, since the handle is going away
		options.Handle.ClearDirty(fc.fileLocks)
		// close the local file
		err = errors.Join(err, options.Handle.GetFileObject().Close())
	}

	flock.Dec()

	// if this is the last lazy handle, clear the lazy flag
	if noCachedHandle && flock.Count() == 0 {
		flock.LazyOpen = false
	}

	return err
}

// ReadInBuffer: Read the local file into a buffer
func (fc *FileCache) ReadInBuffer(options *internal.ReadInBufferOptions) (int, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::ReadInBuffer")()
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	// log.Debug("FileCache::ReadInBuffer : Reading %v bytes from %s", len(options.Data), options.Handle.Path)

	if !openCompleted(options.Handle) {
		flock := fc.fileLocks.Get(options.Handle.Path)
		// openFileInternal requires flock be locked before it's called
		flock.Lock()
		err := fc.openFileInternal(options.Handle, flock)
		flock.Unlock()
		if err != nil {
			return 0, fmt.Errorf("error downloading file %s [%s]", options.Handle.Path, err)
		}
	}

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err(
			"FileCache::ReadInBuffer : error [couldn't find fd in handle] %s",
			options.Handle.Path,
		)
		return 0, syscall.EBADF
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	optCnt := options.Handle.OptCnt.Add(1)
	if (optCnt % defaultCacheUpdateCount) == 0 {
		_ = fc.FileUsed(options.Handle.Path)
	}

	// Removing Pread as it is not supported on Windows
	// return syscall.Pread(options.Handle.FD(), options.Data, options.Offset)
	n, err := f.ReadAt(options.Data, options.Offset)
	// ReadAt gives an error if it reads fewer bytes than the byte array. We discard that error.
	if n < len(options.Data) && err == io.EOF {
		return n, nil
	}
	return n, err
}

// WriteFile: Write to the local file
func (fc *FileCache) WriteFile(options *internal.WriteFileOptions) (int, error) {
	//defer exectime.StatTimeCurrentBlock("FileCache::WriteFile")()
	// The file should already be in the cache since CreateFile/OpenFile was called before and a shared lock was acquired.
	//log.Debug("FileCache::WriteFile : Writing %v bytes from %s", len(options.Data), options.Handle.Path)

	if !openCompleted(options.Handle) {
		flock := fc.fileLocks.Get(options.Handle.Path)
		// openFileInternal requires flock be locked before it's called
		flock.Lock()
		err := fc.openFileInternal(options.Handle, flock)
		flock.Unlock()
		if err != nil {
			return 0, fmt.Errorf("error downloading file for %s [%s]", options.Handle.Path, err)
		}
	}

	var err error

	f := options.Handle.GetFileObject()
	if f == nil {
		log.Err("FileCache::WriteFile : error [couldn't find fd in handle] %s", options.Handle.Path)
		return 0, syscall.EBADF
	}

	// how much will this write grow the file?
	appending := options.Handle.Flags.IsSet(handlemap.HandleOpenedAppend)
	oldSize := int64(0)
	if info, statErr := f.Stat(); statErr == nil {
		oldSize = info.Size()
	}
	writeOffset := options.Offset
	if appending {
		writeOffset = oldSize
	}
	growth := writeOffset + int64(len(options.Data)) - oldSize
	if fc.exceedsHardLimit(growth, options.Handle.Path, "WriteFile") {
		return 0, syscall.ENOSPC
	}

	// Read and write operations are very frequent so updating cache policy for every read is a costly operation
	// Update cache policy every 100 operations (includes both read and write) instead
	optCnt := options.Handle.OptCnt.Add(1)
	if (optCnt % defaultCacheUpdateCount) == 0 {
		_ = fc.FileUsed(options.Handle.Path)
	}

	// Removing Pwrite as it is not supported on Windows
	// bytesWritten, err := syscall.Pwrite(options.Handle.FD(), options.Data, options.Offset)

	var bytesWritten int
	if appending {
		bytesWritten, err = f.Write(options.Data)
	} else {
		bytesWritten, err = f.WriteAt(options.Data, options.Offset)
	}

	// Concurrent writes that extend the same file can count the growth twice. Reconciliation corrects such drift.
	if grown := writeOffset + int64(bytesWritten) - oldSize; grown > 0 {
		fc.cacheSize.Add(grown)
	}

	if err == nil {
		// Mark the handle dirty so the file is written back to storage on FlushFile.
		options.Handle.SetDirty(fc.fileLocks)
	} else {
		log.Err("FileCache::WriteFile : failed to write %s [%s]", options.Handle.Path, err.Error())
	}

	return bytesWritten, err
}

func (fc *FileCache) SyncFile(options internal.SyncFileOptions) error {
	log.Trace("FileCache::SyncFile : handle=%d, path=%s", options.Handle.ID, options.Handle.Path)
	if f := options.Handle.GetFileObject(); f != nil {
		if err := f.Sync(); err != nil {
			log.Err("FileCache::SyncFile : %s local sync failed [%v]", options.Handle.Path, err)
			return syscall.EIO
		}
	}
	return fc.FlushFile(internal.FlushFileOptions{Handle: options.Handle, CloseInProgress: true})
}

// in SyncDir we're not going to clear the file cache for now
// on regular linux its fs responsibility
// func (fc *FileCache) SyncDir(options internal.SyncDirOptions) error {
// 	log.Trace("FileCache::SyncDir : %s", options.Name)

// 	err := fc.NextComponent().SyncDir(options)
// 	if err != nil {
// 		log.Err("FileCache::SyncDir : %s failed", options.Name)
// 		return err
// 	}
// 	// TODO: we can decide here if we want to flush all the files in the directory first or not. Currently I'm just invalidating files
// 	// within the dir
// 	go fc.invalidateDirectory(options.Name)
// 	return nil
// }

// FlushFile: Flush the local file to storage
func (fc *FileCache) FlushFile(options internal.FlushFileOptions) error {

	// update the cache policy
	_ = fc.FileUsed(options.Handle.Path)

	// ignore clean handles
	if !options.Handle.Dirty() {
		return nil
	}

	if options.Handle.GetFileObject() == nil {
		log.Err("FileCache::FlushFile : %s couldn't find fd in handle", options.Handle.Path)
		return syscall.EBADF
	}

	// If lazy write is enabled, stop here
	if fc.lazyWrite && !options.CloseInProgress {
		// As lazy-write is enable, upload will be scheduled when file is closed.
		log.Info(
			"FileCache::FlushFile : %s upload delayed until handle %d closes (lazy write)",
			options.Handle.Path,
			options.Handle.ID,
		)
		return nil
	}

	// acquire flock
	flock := fc.fileLocks.Get(options.Handle.Path)
	flock.Lock()
	defer flock.Unlock()
	return fc.flushFileCloud(options)
}

// file must be locked before calling this function
func (fc *FileCache) flushFileCloud(options internal.FlushFileOptions) error {
	//defer exectime.StatTimeCurrentBlock("FileCache::flushFileCloud")()
	log.Trace("FileCache::flushFileCloud : %s handle=%d", options.Handle.Path, options.Handle.ID)

	// ignore clean handles
	if !options.Handle.Dirty() {
		return nil
	}

	// If lazy write is enabled, stop here
	if fc.lazyWrite && !options.CloseInProgress {
		// As lazy-write is enable, upload will be scheduled when file is closed.
		log.Info(
			"FileCache::flushFileCloud : %s will be flushed when handle %d is closed",
			options.Handle.Path,
			options.Handle.ID,
		)
		return nil
	}

	// decide whether to schedule the upload instead
	select {
	case <-fc.uploadWindow():
		// upload now
	default:
		// schedule is inactive - push to pendingOps
		log.Info("FileCache::flushFileCloud : %s upload deferred (scheduled)", options.Handle.Path)
		fc.addPendingOp(options.Handle.Path, pendingFlags{})
		options.Handle.ClearDirty(fc.fileLocks)
		return nil
	}

	// The application can keep changing the file through this handle while it is uploaded, e.g. when this flush comes
	// from closing a dup'ed or inherited (fork) fd. Hand the dirty state over to Flushing before the snapshot is read,
	// instead of clearing the dirty flag once the upload completes. Writers change the file before they mark the
	// handle dirty, so a change marked before the hand-over is in the snapshot, and a change marked after it keeps the
	// handle dirty for the next flush or close. Dirty() reports Flushing too, so a concurrent flush waits for this
	// upload rather than returning before the data is in storage.
	options.Handle.StartFlush()
	uploaded := false
	// if the upload did not succeed, the handle stays dirty so the next flush or close retries it
	defer func() { options.Handle.EndFlush(fc.fileLocks, uploaded) }()

	// Write to storage
	err := fc.uploadFile(options.Handle.Path)
	// handle errors and update flags
	switch {
	case err == nil:
		uploaded = true
		fc.pendingOps.Delete(options.Handle.Path)
	case isOffline(err) && fc.offlineAccess:
		log.Warn("FileCache::flushFileCloud : %s upload delayed (offline)", options.Handle.Path)
		// add file to upload queue
		fc.addPendingOp(options.Handle.Path, pendingFlags{})
		err = nil
	default:
		log.Err("FileCache::flushFileCloud : %s upload failed [%v]", options.Handle.Path, err)
	}

	return err
}

// copy local file data to cloud storage
func (fc *FileCache) uploadFile(name string) error {
	// Open a new read-only local file handle for the SDK to use to upload
	// stat
	localPath := filepath.Join(fc.tmpPath, name)
	info, err := os.Stat(localPath)
	if err != nil {
		log.Err("FileCache::FlushFile : %s stat failed [%v]", name, err)
		return err
	}
	origMode := info.Mode()
	modeChanged := false
	// open
	f, openErr := common.Open(localPath)
	// fix permissions
	if os.IsPermission(openErr) {
		newMode := origMode | 0444
		err = os.Chmod(localPath, newMode)
		if err == nil {
			modeChanged = true
			log.Info("FileCache::FlushFile : read mode added to file %s", name)
			f, openErr = common.Open(localPath)
		} else {
			log.Err("FileCache::FlushFile : %s unable to add read mode [%v]", name, err)
		}
	}
	if openErr != nil {
		log.Err("FileCache::FlushFile : %s unable to open upload handle [%v]", name, openErr)
		return openErr
	}
	// upload file data
	uploadErr := fc.NextComponent().CopyFromFile(internal.CopyFromFileOptions{Name: name, File: f})
	f.Close()
	// change mode back
	if modeChanged {
		err := os.Chmod(localPath, origMode)
		if err != nil {
			log.Err("FileCache::FlushFile : %s Failed to remove read mode [%v]", name, err)
		}
	}
	// update the mode as well
	if uploadErr == nil {
		// If chmod was done on the file before it was uploaded to container then setting up mode would have been missed
		// Such file names are added to this map and here post upload we try to set the mode correctly
		// Delete the entry from map so that any further flush do not try to update the mode again
		_, found := fc.missedChmodList.LoadAndDelete(name)
		if found {
			// If file is found in map it means last chmod was missed on this

			// When chmod on container was missed, local file was updated with correct mode
			// Here take the mode from local cache and update the container accordingly
			err = fc.chmodInternal(internal.ChmodOptions{Name: name, Mode: origMode})
			if err != nil {
				// chmod was missed earlier for this file and doing it now also
				// resulted in error so ignore this one and proceed for flush handling
				log.Err("FileCache::FlushFile : %s chmod failed [%v]", name, err)
				fc.missedChmodList.LoadOrStore(name, true)
			}
		}
	}

	return uploadErr
}

// GetAttr: Consolidate attributes from storage and local cache
func (fc *FileCache) GetAttr(options internal.GetAttrOptions) (*internal.ObjAttr, error) {
	// Don't log these by default, as it noticeably affects performance
	// log.Trace("FileCache::GetAttr : %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::GetAttr : invalid path %s", options.Name)
		return &internal.ObjAttr{}, err
	}

	// For get attr, there are three different path situations we have to potentially handle.
	// 1. Path in cloud storage but not in local cache
	// 2. Path not in cloud storage but in local cache (this could happen if we recently created the file [and are currently writing to it]) (also supports immutable containers)
	// 3. Path in cloud storage and in local cache (this could result in dirty properties on the service if we recently wrote to the file)

	// If the file is being downloaded or deleted, the size and mod time will be incorrect
	// wait for download or deletion to complete before getting local file info
	flock := fc.fileLocks.Get(options.Name)
	flock.RLock()

	// Path in local cache, open, and dirty so cache is the source of truth for attributes.
	localPath := filepath.Join(fc.tmpPath, options.Name)
	if flock.Count() > 0 && flock.DirtyCount() > 0 {
		if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
			flock.RUnlock()
			return internal.NewLocalObjAttr(options.Name, info), nil
		}
	}

	// To cover case 1, get attributes from storage
	inCloud := false
	attrs, remoteErr := fc.NextComponent().GetAttr(options)

	// Only stat the local copy when it can change the answer: the file is tracked by the cache policy
	// (case 3), or cloud storage did not return it (case 2). This avoids a syscall on most lookups.
	var info os.FileInfo
	localErr := os.ErrNotExist
	if remoteErr != nil || attrs == nil || (!attrs.IsDir() && fc.policy.IsCached(localPath)) {
		info, localErr = os.Stat(localPath)
		if localErr != nil && !isNotExist(localErr) {
			log.Warn("FileCache::GetAttr : %s unexpected stat error [%v]", options.Name, localErr)
		}
	}
	flock.RUnlock()

	switch {
	case remoteErr == nil: // object found
		inCloud = true
	case !isOffline(remoteErr) && isNotExist(remoteErr): // object not found
		log.Debug("FileCache::GetAttr : %s does not exist in cloud storage", options.Name)
	case fc.offlineAccess && isOffline(remoteErr): // offline access
		switch {
		case cachedData(remoteErr): // use offline attributes
			inCloud = !isNotExist(remoteErr)
		case fc.notInCloud(options.Name): // use parent directory attributes
			inCloud = false
		case localErr == nil: // no attributes, but allow access to local file
			log.Warn("FileCache::GetAttr : %s missing attrs, using stat (offline)", options.Name)
		default: // cloud state unknown
			log.Err("FileCache::GetAttr : %s cloud state unknown (offline)", options.Name)
			return nil, remoteErr
		}
		log.Debug("FileCache::GetAttr : %s exists=%t (offline)", options.Name, inCloud)
	default: // other errors
		log.Err("FileCache::GetAttr : %s GetAttr failed. Here's why: %v", options.Name, remoteErr)
		return nil, remoteErr
	}

	// To cover cases 2 and 3, grab the attributes from the local cache
	if localErr == nil {
		if !inCloud { // Case 2 (only in local cache)
			log.Debug("FileCache::GetAttr : serving %s attr from local cache", options.Name)
			attrs = internal.NewLocalObjAttr(options.Name, info)
		} else if !info.IsDir() { // Case 3 (file in cloud storage and in local cache) so update the relevant attributes
			// attrs is a pointer returned by NextComponent
			// modifying attrs could corrupt cached directory listings
			// to update properties, we need to make a deep copy first
			newAttr := *attrs
			newAttr.Mtime = info.ModTime()
			newAttr.Size = info.Size()
			attrs = &newAttr
		}
	}

	exists := inCloud || localErr == nil
	if !exists {
		return nil, syscall.ENOENT
	}

	return attrs, nil
}

// RenameFile: Invalidate the file in local cache.
func (fc *FileCache) RenameFile(options internal.RenameFileOptions) error {
	log.Trace("FileCache::RenameFile : src=%s, dst=%s", options.Src, options.Dst)

	if err := fc.validateObjectName(options.Src); err != nil {
		log.Err("FileCache::RenameFile : invalid src path %s", options.Src)
		return err
	}
	if err := fc.validateObjectName(options.Dst); err != nil {
		log.Err("FileCache::RenameFile : invalid dst path %s", options.Dst)
		return err
	}

	// acquire file locks
	sflock := fc.fileLocks.Get(options.Src)
	dflock := fc.fileLocks.Get(options.Dst)
	// always lock files in lexical order to prevent deadlock
	if options.Src < options.Dst {
		sflock.Lock()
		dflock.Lock()
	} else {
		dflock.Lock()
		sflock.Lock()
	}
	defer sflock.Unlock()
	defer dflock.Unlock()

	err := fc.NextComponent().RenameFile(options)
	localOnly := isNotExist(err)
	err = fc.resolveCloudNotFoundError(options.Src, err, "RenameFile", true)
	if fc.offlineAccess && isOffline(err) {
		// offline renames require a cached src, since pendingOps only records uploads and deletes
		if _, statErr := os.Stat(filepath.Join(fc.tmpPath, options.Src)); statErr != nil {
			log.Err("FileCache::RenameFile : %s Offline rename failed (no cache)", options.Src)
			return err
		} else {
			log.Debug("FileCache::RenameFile : %s Offline rename allowed", options.Src)
			// make sure src is in pendingOps so renamePendingOp works correctly
			_, srcAlreadyPending := fc.pendingOps.LoadOrStore(options.Src, pendingFlags{})
			if !srcAlreadyPending {
				log.Info("FileCache::RenameFile : %s Added src to pendingOps", options.Src)
			}
			err = nil
		}
	}
	if err != nil {
		log.Err("FileCache::RenameFile : %s rename failed [%v]", options.Src, err)
		return err
	}

	return fc.renameLocalFile(options.Src, options.Dst, sflock, dflock, localOnly)
}

// source and destination files should already be locked before calling this function
func (fc *FileCache) renameLocalFile(
	srcName, dstName string,
	sflock, dflock *common.LockMapItem,
	localOnly bool,
) error {
	localSrcPath := filepath.Join(fc.tmpPath, srcName)
	localDstPath := filepath.Join(fc.tmpPath, dstName)

	dstInfo, dstErr := os.Stat(localDstPath)
	if runtime.GOOS == "windows" && dstErr == nil {
		if !dstInfo.IsDir() && dstInfo.Mode().Perm()&0o200 == 0 {
			fc.clearCacheFileReadOnly(localDstPath)
		}
	}

	err := os.Rename(localSrcPath, localDstPath)
	switch {
	case err == nil:
		log.Debug(
			"FileCache::renameLocalFile : %s -> %s Successfully renamed local file",
			localSrcPath,
			localDstPath,
		)
		// the rename replaced any cached copy of dst
		if dstErr == nil && dstInfo.Mode().IsRegular() {
			fc.cacheSize.Add(-dstInfo.Size())
		}
		fc.policy.CacheValid(localDstPath)

	case isNotExist(err):
		if localOnly {
			// neither cloud nor file cache has this file, so return ENOENT
			log.Err("FileCache::renameLocalFile : %s source file not found", srcName)
			return syscall.ENOENT
		} else {
			// Case 1
			log.Info("FileCache::renameLocalFile : %s source file not cached", localSrcPath)
		}
	default:
		// unexpected error from os.Rename
		log.Err(
			"FileCache::renameLocalFile : os.Rename(%s -> %s) failed. Here's why: %v",
			localSrcPath,
			localDstPath,
			err,
		)
		// check if the file is open
		if sflock.Count() > 0 {
			log.Warn(
				"FileCache::renameLocalFile : open local file (%s) will be uploaded as %s on close.",
				localSrcPath,
				dstName,
			)
		}
	}

	// delete the source from our cache policy
	// this will also delete the source file from local storage (if rename failed)
	fc.policy.CachePurge(localSrcPath)

	// rename open handles
	fc.renameOpenHandles(srcName, dstName, sflock, dflock)
	// update pending cloud ops
	fc.renamePendingOp(fc.getObjectName(localSrcPath), fc.getObjectName(localDstPath))

	return nil
}

// flock must be locked for both src and dst
func (fc *FileCache) renamePendingOp(srcName, dstName string) {
	value, operationPending := fc.pendingOps.LoadAndDelete(srcName)
	if operationPending {
		opFlags := value.(pendingFlags)
		fc.addPendingOp(srcName, pendingFlags{isDir: opFlags.isDir, isDeletion: true})
		fc.addPendingOp(dstName, opFlags)
	}
}

// flock must be locked for both files
func (fc *FileCache) renameOpenHandles(
	srcName, dstName string,
	sflock, dflock *common.LockMapItem,
) {
	// update open handles
	if sflock.Count() > 0 {
		// update any open handles to the file with its new name
		handlemap.GetHandles().Range(func(key, value any) bool {
			handle := value.(*handlemap.Handle)
			handle.Lock()
			if handle.Path == srcName {
				handle.Path = dstName
			}
			handle.Unlock()
			return true
		})
		// copy the number of open handles to the new name
		for sflock.Count() > 0 {
			sflock.Dec()
			dflock.Inc()
		}
		// copy flags
		dflock.LazyOpen = sflock.LazyOpen
	}
}

// TruncateFile: Update the file with its new size.
func (fc *FileCache) TruncateFile(options internal.TruncateFileOptions) error {
	log.Trace("FileCache::TruncateFile : name=%s, size=%d", options.Name, options.NewSize)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::TruncateFile : invalid path %s", options.Name)
		return err
	}

	localGrowth := options.NewSize - cachedSize(filepath.Join(fc.tmpPath, options.Name))
	if fc.exceedsHardLimit(localGrowth, options.Name, "TruncateFile") {
		return syscall.ENOSPC
	}

	if options.Handle != nil {
		// The call is coming from an open handle, so we can just truncate the local file, and the change will be
		// flushed to storage on close.
		if !openCompleted(options.Handle) {
			flock := fc.fileLocks.Get(options.Name)
			flock.Lock()
			err := fc.openFileInternal(options.Handle, flock)
			flock.Unlock()
			if err != nil {
				return fmt.Errorf("error downloading file for %s [%w]", options.Handle.Path, err)
			}
		}

		f := options.Handle.GetFileObject()
		if f == nil {
			log.Err("FileCache::TruncateFile : %s missing fd in handle for", options.Name)
			return syscall.EBADF
		}

		info, statErr := f.Stat()
		if statErr == nil && info.Size() == options.NewSize {
			return nil
		}

		err := f.Truncate(options.NewSize)
		if err != nil {
			log.Err(
				"FileCache::TruncateFile : error truncating file %s [%s]",
				options.Handle.Path,
				err.Error(),
			)
			return err
		}
		if statErr == nil {
			fc.cacheSize.Add(options.NewSize - info.Size())
		}

		options.Handle.SetDirty(fc.fileLocks)

		return nil
	}

	var offlineOkay bool
	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	// check local file
	localPath := filepath.Join(fc.tmpPath, options.Name)
	info, localErr := os.Stat(localPath)

	cloudErr := fc.NextComponent().TruncateFile(options)
	cloudErr = fc.resolveCloudNotFoundError(options.Name, cloudErr, "TruncateFile", true)
	if isOffline(cloudErr) && fc.offlineAccess {
		// is file data needed?
		needData := options.NewSize == 0
		haveData := localErr == nil
		switch {
		case haveData:
			log.Debug("FileCache::TruncateFile : %s Offline truncate allowed", options.Name)
			offlineOkay = true
		case !needData:
			log.Debug("FileCache::TruncateFile : %s Creating file (offline)", options.Name)
			if f, err := fc.openCacheFile(
				localPath,
				os.O_CREATE|os.O_WRONLY|os.O_TRUNC,
				fc.defaultPermission,
			); err == nil {
				info, localErr = f.Stat()
				f.Close()
				offlineOkay = true
			} else {
				log.Err(
					"FileCache::TruncateFile : %s Offline create failed [%v]",
					options.Name,
					err,
				)
			}
		default:
			log.Info("FileCache::TruncateFile : %s Need file data (offline)", options.Name)
		}
	}
	if cloudErr != nil && !offlineOkay {
		log.Err("FileCache::TruncateFile : %s failed to truncate [%v]", options.Name, cloudErr)
		return cloudErr
	}

	// Update the size of the file in the local cache
	if localErr == nil {
		fc.policy.CacheValid(localPath)
		if info.Size() != options.NewSize {
			err := os.Truncate(localPath, options.NewSize)
			if os.IsPermission(err) && fc.clearCacheFileReadOnly(localPath) {
				err = os.Truncate(localPath, options.NewSize)
			}
			if err != nil {
				log.Err(
					"FileCache::TruncateFile : %s failed to truncate cached file [%v]",
					localPath,
					err,
				)
				return err
			}
			fc.cacheSize.Add(options.NewSize - info.Size())
			if offlineOkay {
				fc.addPendingOp(options.Name, pendingFlags{})
				log.Warn("FileCache::TruncateFile : %s operation queued (offline)", options.Name)
			}
		}
	}

	return nil
}

// Chmod : Update the file with its new permissions
func (fc *FileCache) Chmod(options internal.ChmodOptions) error {
	log.Trace("FileCache::Chmod : Change mode of path %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::Chmod : invalid path %s", options.Name)
		return err
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	return fc.chmodInternal(options)
}

// flock must be locked before calling this function
func (fc *FileCache) chmodInternal(options internal.ChmodOptions) error {
	log.Trace("FileCache::Chmod : Change mode of path %s", options.Name)
	var offlineOkay bool

	// check local file
	localPath := filepath.Join(fc.tmpPath, options.Name)
	info, localErr := os.Stat(localPath)

	// Update the file in cloud storage
	cloudErr := fc.NextComponent().Chmod(options)
	cloudErr = fc.resolveCloudNotFoundError(options.Name, cloudErr, "Chmod", false)
	switch {
	// for offline access to work, there needs to be a cached file on which to write the mode
	case isOffline(cloudErr) && fc.offlineAccess && localErr == nil:
		log.Debug("FileCache::Chmod : %s operating on cache (offline)", options.Name)
		offlineOkay = true
	// EIO means local-only file (pending upload)
	case cloudErr == syscall.EIO:
		log.Info("FileCache::Chmod : %s operating on cache (object not found)", options.Name)
	// return all other cloud errors
	case cloudErr != nil:
		log.Err("FileCache::Chmod : %s failed [%v]", options.Name, cloudErr)
		return cloudErr
	}

	// Cloud succeeded (or offline with local file)
	if localErr != nil {
		// File not in cache - verify cloud actually has it (protects against nil-returning backends)
		cloudStateKnown, inCloud, _ := fc.checkCloud(options.Name)
		if cloudStateKnown && inCloud {
			// Cloud confirms object exists, chmod succeeded there, nothing local to update
			return nil
		}
		// Can't confirm cloud state or object doesn't exist
		log.Err("FileCache::Chmod : %s not in cache and cloud state uncertain", options.Name)
		return localErr
	}

	// Update the mode of the file in the local cache
	fc.policy.CacheValid(localPath)
	if info.Mode() != options.Mode {
		err := os.Chmod(localPath, options.Mode)
		if err != nil {
			log.Err("FileCache::Chmod : %s local chmod failed [%v]", options.Name, err)
			return err
		}
		// record info for later cloud sync
		fc.missedChmodList.LoadOrStore(options.Name, true)
		if offlineOkay {
			log.Warn("FileCache::Chmod : %s operation queued (offline)", options.Name)
			fc.addPendingOp(options.Name, pendingFlags{})
		}
	}

	return nil
}

// Chown : Update the file with its new owner and group
func (fc *FileCache) Chown(options internal.ChownOptions) error {
	log.Trace("FileCache::Chown : Change owner of path %s", options.Name)

	if err := fc.validateObjectName(options.Name); err != nil {
		log.Err("FileCache::Chown : invalid path %s", options.Name)
		return err
	}

	flock := fc.fileLocks.Get(options.Name)
	flock.Lock()
	defer flock.Unlock()

	// check cache
	localPath := filepath.Join(fc.tmpPath, options.Name)
	_, localErr := os.Stat(localPath)

	// Update the file in cloud storage
	err := fc.NextComponent().Chown(options)
	err = fc.resolveCloudNotFoundError(options.Name, err, "Chown", false)
	switch {
	// for offline access to work, there needs to be a cached file on which to write the owner
	// note: we don't add to pending ops since we have no mechanism to replay chown to cloud
	case isOffline(err) && fc.offlineAccess && localErr == nil:
		log.Debug("FileCache::Chown : %s operating on cache (offline)", options.Name)
	// EIO means local-only file (pending upload) - we can't sync ownership to cloud
	case err == syscall.EIO:
		log.Info(
			"FileCache::Chown : %s local-only file, cannot sync ownership to cloud",
			options.Name,
		)
		return err
	// return all other cloud errors
	case err != nil:
		log.Err("FileCache::Chown : %s failed to change owner [%s]", options.Name, err.Error())
		return err
	}

	// Cloud succeeded (or offline with local file)
	if localErr != nil {
		// File not in cache - verify cloud actually has it (protects against nil-returning backends)
		cloudStateKnown, inCloud, _ := fc.checkCloud(options.Name)
		if cloudStateKnown && inCloud {
			// Cloud confirms object exists, chown succeeded there, nothing local to update
			return nil
		}
		// Can't confirm cloud state or object doesn't exist
		log.Err("FileCache::Chown : %s not in cache and cloud state uncertain", options.Name)
		return localErr
	}

	// Update the owner and group of the file in the local cache
	fc.policy.CacheValid(localPath)

	// locally, do nothing on Windows
	if runtime.GOOS == "windows" {
		return nil
	}

	// update local file
	err = os.Chown(localPath, options.Owner, options.Group)
	if err != nil {
		log.Err("FileCache::Chown : %s owner change failed [%v]", localPath, err)
		return err
	}

	return nil
}

// wrapper for CacheValid which takes (object) name
func (fc *FileCache) FileUsed(name string) error {
	if err := fc.validateObjectName(name); err != nil {
		return err
	}
	// Mark the file as recently used in the cache policy
	fc.policy.CacheValid(filepath.Join(fc.tmpPath, name))
	return nil
}

// ------------------------- Factory -------------------------------------------

// Pipeline will call this method to create your object, initialize your variables here
// << DO NOT DELETE ANY AUTO GENERATED CODE HERE >>
func NewFileCacheComponent() internal.Component {
	comp := &FileCache{
		fileLocks: common.NewLockMap(),
	}
	comp.SetName(compName)
	config.AddConfigChangeEventListener(comp)
	return comp
}

// On init register this component to pipeline and supply your constructor
func init() {
	internal.AddComponent(compName, NewFileCacheComponent)
}
