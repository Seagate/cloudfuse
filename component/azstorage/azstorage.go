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

package azstorage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/handlemap"
	"github.com/Seagate/cloudfuse/internal/stats_manager"
)

// AzStorage Wrapper type around azure go-sdk (track-1)
type AzStorage struct {
	internal.BaseComponent
	storage     AzConnection
	stConfig    AzStorageConfig
	startTime   time.Time
	listBlocked bool
	state       connectionState
	ctx         context.Context
	cancelFn    context.CancelFunc
}

type connectionState struct {
	sync.Mutex
	lastConnectionAttempt *time.Time
	firstOffline          *time.Time
	retryTicker           *time.Ticker
}

const compName = "azstorage"

// Verification to check satisfaction criteria with Component Interface
var _ internal.Component = &AzStorage{}

var azStatsCollector *stats_manager.StatsCollector

func (az *AzStorage) Name() string {
	return az.BaseComponent.Name()
}

func (az *AzStorage) SetName(name string) {
	az.BaseComponent.SetName(name)
}

func (az *AzStorage) SetNextComponent(c internal.Component) {
	az.BaseComponent.SetNextComponent(c)
}

// Configure : Pipeline will call this method after constructor so that you can read config and initialize yourself
func (az *AzStorage) Configure(isParent bool) error {
	log.Trace("AzStorage::Configure : %s", az.Name())

	conf := AzStorageOptions{}
	err := config.UnmarshalKey(az.Name(), &conf)
	if err != nil {
		log.Err("AzStorage::Configure : config error [invalid config attributes]")
		return fmt.Errorf("config error in %s [%s]", az.Name(), err.Error())
	}

	err = config.UnmarshalKey("restricted-characters-windows", &conf.RestrictedCharsWin)
	if err != nil {
		log.Err(
			"AzStorage::Configure : config error [unable to obtain restricted-characters-windows]",
		)
		return err
	}

reconfigure:

	err = ParseAndValidateConfig(az, conf)
	if err != nil {
		log.Err("AzStorage::Configure : Config validation failed [%s]", err.Error())
		return fmt.Errorf("config error in %s [%s]", az.Name(), err.Error())
	}

	err = az.configureAndTest(isParent)
	if err != nil {
		log.Err("AzStorage::Configure : Failed to validate storage account [%s]", err.Error())
		return err
	}

	// If user has not specified the account type then detect it's HNS or FNS
	if conf.AccountType == "" && !config.IsSet(compName+".use-adls") && az.storage.IsAccountADLS() {
		log.Crit(
			"AzStorage::Configure : Auto detected account type as adls, reconfiguring storage connection.",
		)
		az.storage = nil
		conf.AccountType = "adls"
		goto reconfigure
	}

	return nil
}

func (az *AzStorage) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.Consumer()
}

// OnConfigChange : When config file is changed, this will be called by pipeline. Refresh required config here
func (az *AzStorage) OnConfigChange() {
	log.Trace("AzStorage::OnConfigChange : %s", az.Name())

	conf := AzStorageOptions{}
	err := config.UnmarshalKey(az.Name(), &conf)
	if err != nil {
		log.Err("AzStorage::OnConfigChange : Config error [invalid config attributes]")
		return
	}

	err = ParseAndReadDynamicConfig(az, conf, true)
	if err != nil {
		log.Err("AzStorage::OnConfigChange : failed to reparse config [%s]", err.Error())
		return
	}

	err = az.storage.UpdateConfig(az.stConfig)
	if err != nil {
		log.Err("AzStorage::OnConfigChange : failed to UpdateConfig [%s]", err.Error())
		return
	}

	// dynamic update of the sdk log listener
	setSDKLogListener()
}

func (az *AzStorage) configureAndTest(isParent bool) error {
	az.storage = NewAzStorageConnection(az.stConfig)

	err := az.storage.SetupPipeline()
	if err != nil {
		log.Err("AzStorage::configureAndTest : Failed to create container URL [%s]", err.Error())
		return err
	}

	// set SDK log listener to log the requests and responses
	setSDKLogListener()

	err = az.storage.SetPrefixPath(az.stConfig.prefixPath)
	if err != nil {
		log.Err("AzStorage::configureAndTest : Failed to set prefix path [%s]", err.Error())
		return err
	}

	// The daemon runs all pipeline Configure code twice. isParent allows us to only validate credentials in parent mode, preventing a second unnecessary REST call.
	// skip-mount-validation bypasses that probe entirely. It does not enter BlockBlob/Datalake TestPipeline, so the ADLS Blob+DFS parallel probes are unchanged when the flag is false.
	if isParent {
		if az.stConfig.skipMountValidation {
			log.Crit(
				"AzStorage::configureAndTest : Authentication validation explicitly skipped. A successful mount does not guarantee access to Storage; authentication, permission, and connectivity failures will surface on subsequent filesystem operations.",
			)
		} else {
			err = az.storage.TestPipeline()
			if err != nil {
				log.Err(
					"AzStorage::configureAndTest : Failed to validate credentials [%s]",
					err.Error(),
				)
				return fmt.Errorf(
					"failed to authenticate %s credentials with error [%s]",
					az.Name(),
					err.Error(),
				)
			}
		}
	}

	return nil
}

// Start : Initialize the go-sdk pipeline here and test auth is working fine
func (az *AzStorage) Start(ctx context.Context) error {
	log.Trace("AzStorage::Start : Starting component %s", az.Name())
	// On mount block the ListBlob call for certain amount of time
	az.startTime = time.Now()
	az.listBlocked = true

	// create stats collector for azstorage
	azStatsCollector = stats_manager.NewStatsCollector(az.Name())
	log.Debug("Starting azstorage stats collector")
	// create a shared context for all cloud operations, with ability to cancel
	az.ctx, az.cancelFn = context.WithCancel(ctx)
	// create the retry ticker
	az.state.retryTicker = time.NewTicker(time.Duration(az.stConfig.backoffTime) * time.Second)
	az.state.retryTicker.Stop() // stop it for now, we will start it when we are offline
	go func() {
		for range az.state.retryTicker.C {
			az.CloudConnected()
		}
	}()

	return nil
}

// Stop : Disconnect all running operations here
func (az *AzStorage) Stop() error {
	log.Trace("AzStorage::Stop : Stopping component %s", az.Name())
	azStatsCollector.Destroy()
	return nil
}

// ------------------------- Connectivity check -------------------------------------------

// Online check
func (az *AzStorage) CloudConnected() bool {
	log.Trace("AzStorage::CloudConnected")
	connected := az.state.firstOffline == nil
	// don't check the connection when it's up, or if we are not ready to retry
	if connected || !az.timeToRetry() {
		return connected
	}
	// check connection
	ctx, cancelFun := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelFun()
	err := az.storage.ConnectionOkay(ctx)
	log.Debug("AzStorage::CloudConnected : err is %v", err)
	nowConnected := az.updateConnectionState(err)
	return nowConnected
}

func (az *AzStorage) timeToRetry() bool {
	timeSinceLastAttempt := time.Since(*az.state.lastConnectionAttempt)
	switch {
	case timeSinceLastAttempt < time.Duration(az.stConfig.backoffTime)*time.Second:
		// minimum delay before retrying
		return false
	case timeSinceLastAttempt > 90*time.Second:
		// maximum delay
		return true
	default:
		// when between the minimum and maximum delay, we use an exponential backoff
		timeOfflineAtLastAttempt := az.state.lastConnectionAttempt.Sub(*az.state.firstOffline)
		return timeSinceLastAttempt > timeOfflineAtLastAttempt
	}
}

func (az *AzStorage) updateConnectionState(err error) bool {
	az.state.Lock()
	defer az.state.Unlock()

	// A context.Canceled error means az.ctx was already cancelled by us when we went offline.
	// It carries no new connectivity information, so we must not update state.
	if errors.Is(err, context.Canceled) {
		return az.state.firstOffline == nil
	}

	currentTime := time.Now()
	az.state.lastConnectionAttempt = &currentTime
	connected := !isOfflineError(err)
	wasConnected := az.state.firstOffline == nil
	stateChanged := connected != wasConnected
	if stateChanged {
		log.Warn("AzStorage::updateConnectionState : connected is now: %t", connected)
		if connected {
			az.state.firstOffline = nil
			// reset the context to allow new requests
			az.ctx, az.cancelFn = context.WithCancel(context.Background())
			// stop the retry ticker
			az.state.retryTicker.Stop()
		} else {
			az.state.firstOffline = &currentTime
			// cancel all outstanding requests
			az.cancelFn()
			log.Warn("AzStorage::updateConnectionState : cancelled all outstanding requests")
			// reset the ticker to retry the connection
			az.state.retryTicker.Reset(time.Duration(az.stConfig.backoffTime) * time.Second)
		}
	}
	return connected
}

func isOfflineError(err error) bool {
	// handle common error cases
	switch {
	case err == nil:
		return false
	case errors.Is(err, syscall.ENOENT):
		return false
	case errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.Is(err, context.Canceled):
		return true
	case errors.Is(err, syscall.ECONNREFUSED):
		return true
	case errors.Is(err, &common.CloudUnreachableError{}):
		return true
	default:
		var respErr *azcore.ResponseError
		errors.As(err, &respErr)
		if respErr != nil && storeBlobErrToErr(respErr) != ErrUnknown {
			log.Debug("isOfflineError: errors.As(err, &respErr)")
			return false
		}
		// log the error details
		unwrappedErr := err
		for unwrappedErr != nil {
			log.Debug(
				"isOfflineError: Uncaught AZ error is of type \"%T\" and value [%v].\n",
				unwrappedErr,
				unwrappedErr,
			)
			unwrappedErr = errors.Unwrap(unwrappedErr)
		}
		return false
	}
}

// handleStorageError updates connection state and wraps offline errors.
// Returns CloudUnreachableError for offline conditions, original error otherwise.
func (az *AzStorage) handleStorageError(err error) error {
	az.updateConnectionState(err)
	if isOfflineError(err) {
		return common.NewCloudUnreachableError(err)
	}
	return err
}

// ------------------------- Container listing -------------------------------------------
func (az *AzStorage) ListContainers() ([]string, error) {
	return az.storage.ListContainers(az.ctx)
}

// ------------------------- Core Operations -------------------------------------------

// Directory operations
func (az *AzStorage) CreateDir(options internal.CreateDirOptions) error {
	log.Trace("AzStorage::CreateDir : %s", options.Name)

	err := az.storage.CreateDirectory(az.ctx, internal.TruncateDirName(options.Name))
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			createDir,
			options.Name,
			map[string]any{mode: options.Mode.String()},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, createDir, (int64)(1))
	}

	return err
}

func (az *AzStorage) DeleteDir(options internal.DeleteDirOptions) error {
	log.Trace("AzStorage::DeleteDir : %s", options.Name)

	err := az.storage.DeleteDirectory(az.ctx, internal.TruncateDirName(options.Name))
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(deleteDir, options.Name, nil)
		azStatsCollector.UpdateStats(stats_manager.Increment, deleteDir, (int64)(1))
	}

	return err
}

func formatListDirName(path string) string {
	// If we check the root directory, make sure we pass "" instead of "/"
	// If we aren't checking the root directory, then we want to extend the directory name so List returns all children and does not include the path itself.
	if path == "/" {
		path = ""
	} else if path != "" {
		path = internal.ExtendDirName(path)
	}
	return path
}

func (az *AzStorage) IsDirEmpty(options internal.IsDirEmptyOptions) bool {
	log.Trace("AzStorage::IsDirEmpty : %s", options.Name)
	list, _, err := az.storage.List(az.ctx, formatListDirName(options.Name), nil, 1)
	err = az.handleStorageError(err)
	if err != nil {
		log.Err("AzStorage::IsDirEmpty : error listing [%s]", err)
		return false
	}
	if len(list) == 0 {
		return true
	}
	return false
}

func (az *AzStorage) StreamDir(
	options internal.StreamDirOptions,
) ([]*internal.ObjAttr, string, error) {
	log.Trace(
		"AzStorage::StreamDir : Path %s, offset %d, count %d",
		options.Name,
		options.Offset,
		options.Count,
	)

	if az.listBlocked {
		diff := time.Since(az.startTime)
		if diff.Seconds() > float64(az.stConfig.cancelListForSeconds) {
			az.listBlocked = false
			log.Info("AzStorage::StreamDir : Unblocked List API")
		} else {
			log.Info(
				"AzStorage::StreamDir : Blocked List API for %d more seconds",
				int(az.stConfig.cancelListForSeconds)-int(diff.Seconds()),
			)
			return make([]*internal.ObjAttr, 0), "", nil
		}
	}

	path := formatListDirName(options.Name)
	if options.Count == 0 {
		options.Count = common.MaxDirListCount
	}

	new_list, new_marker, err := az.storage.List(az.ctx, path, &options.Token, options.Count)
	err = az.handleStorageError(err)
	if err != nil {
		log.Err("AzStorage::StreamDir : Failed to read dir [%s]", err)
		return new_list, "", err
	}

	log.Debug(
		"AzStorage::StreamDir : Retrieved %d objects with %s marker for Path %s",
		len(new_list),
		options.Token,
		path,
	)

	if new_marker == nil {
		new_marker = new("")
	} else if *new_marker != "" {
		log.Debug("AzStorage::StreamDir : next-marker %s for Path %s", *new_marker, path)
		if len(new_list) == 0 {
			/* In some customer scenario we have seen that new_list is empty but marker is not empty
			   which means backend has not returned any items this time but there are more left.
			   If we return back this empty list to libfuse layer it will assume listing has completed
			   and will terminate the readdir call. As there are more items left on the server side we
			   need to retry getting a list here.
			*/
			log.Warn(
				"AzStorage::StreamDir : next-marker %s but current list is empty. Need to retry listing",
				*new_marker,
			)
			options.Token = *new_marker
			return az.StreamDir(options)
		}
	}

	// if path is empty, it means it is the root, relative to the mounted directory
	if len(path) == 0 {
		path = "/"
	}
	azStatsCollector.PushEvents(streamDir, path, map[string]any{count: len(new_list)})

	// increment streamdir call count
	azStatsCollector.UpdateStats(stats_manager.Increment, streamDir, (int64)(1))

	return new_list, *new_marker, nil
}

func (az *AzStorage) RenameDir(options internal.RenameDirOptions) error {
	log.Trace("AzStorage::RenameDir : %s to %s", options.Src, options.Dst)
	options.Src = internal.TruncateDirName(options.Src)
	options.Dst = internal.TruncateDirName(options.Dst)

	err := az.storage.RenameDirectory(az.ctx, options.Src, options.Dst)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			renameDir,
			options.Src,
			map[string]any{src: options.Src, dest: options.Dst},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, renameDir, (int64)(1))
	}
	return err
}

// File operations
func (az *AzStorage) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	log.Trace("AzStorage::CreateFile : %s", options.Name)

	// Create a handle object for the file being created
	// This handle will be added to handlemap by the first component in pipeline
	handle := handlemap.NewHandle(options.Name)
	if handle == nil {
		log.Err("AzStorage::CreateFile : Failed to create handle for %s", options.Name)
		return nil, syscall.EFAULT
	}

	err := az.storage.CreateFile(az.ctx, options.Name, options.Mode)
	err = az.handleStorageError(err)
	if err != nil {
		return nil, err
	}
	handle.Mtime = time.Now()

	azStatsCollector.PushEvents(
		createFile,
		options.Name,
		map[string]any{mode: options.Mode.String()},
	)
	azStatsCollector.UpdateStats(stats_manager.Increment, createFile, (int64)(1))

	// increment open file handles count
	azStatsCollector.UpdateStats(stats_manager.Increment, openHandles, (int64)(1))

	return handle, nil
}

func (az *AzStorage) OpenFile(options internal.OpenFileOptions) (*handlemap.Handle, error) {
	log.Trace("AzStorage::OpenFile : %s", options.Name)

	attr, err := az.storage.GetAttr(az.ctx, options.Name)
	err = az.handleStorageError(err)
	if err != nil {
		return nil, err
	}

	// Create a handle object for the file being opened
	// This handle will be added to handlemap by the first component in pipeline
	handle := handlemap.NewHandle(options.Name)
	if handle == nil {
		log.Err("AzStorage::OpenFile : Failed to create handle for %s", options.Name)
		return nil, syscall.EFAULT
	}
	handle.Size = int64(attr.Size)
	handle.Mtime = attr.Mtime

	// increment open file handles count
	azStatsCollector.UpdateStats(stats_manager.Increment, openHandles, (int64)(1))

	return handle, nil
}

func (az *AzStorage) ReleaseFile(options internal.ReleaseFileOptions) error {
	log.Trace("AzStorage::ReleaseFile : %s", options.Handle.Path)

	// decrement open file handles count
	azStatsCollector.UpdateStats(stats_manager.Decrement, openHandles, (int64)(1))

	return nil
}

func (az *AzStorage) DeleteFile(options internal.DeleteFileOptions) error {
	log.Trace("AzStorage::DeleteFile : %s", options.Name)

	err := az.storage.DeleteFile(az.ctx, options.Name)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(deleteFile, options.Name, nil)
		azStatsCollector.UpdateStats(stats_manager.Increment, deleteFile, (int64)(1))
	}

	return err
}

func (az *AzStorage) RenameFile(options internal.RenameFileOptions) error {
	log.Trace("AzStorage::RenameFile : %s to %s", options.Src, options.Dst)

	err := az.storage.RenameFile(az.ctx, options.Src, options.Dst, options.SrcAttr)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			renameFile,
			options.Src,
			map[string]any{src: options.Src, dest: options.Dst},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, renameFile, (int64)(1))
	}
	return err
}

func (az *AzStorage) ReadInBuffer(options *internal.ReadInBufferOptions) (length int, err error) {
	//log.Trace("AzStorage::ReadInBuffer : Read %s from %d offset", h.Path, offset)

	var size int64
	var path string
	if options.Handle != nil {
		size = atomic.LoadInt64(&options.Handle.Size)
		path = options.Handle.Path
	} else {
		size = options.Size
		path = options.Path
		if len(path) == 0 {
			log.Err("AzStorage::ReadInBuffer : Path not given for download")
			return 0, fmt.Errorf("path not given for download")
		}
	}

	if options.Offset > size {
		return 0, syscall.ERANGE
	}

	var dataLen = int64(len(options.Data))
	if size < (options.Offset + int64(len(options.Data))) {
		dataLen = size - options.Offset
	}

	if dataLen == 0 {
		return 0, nil
	}

	length, err = az.storage.ReadInBuffer(
		az.ctx,
		path,
		options.Offset,
		dataLen,
		options.Data,
		options.Etag,
	)
	if err != nil {
		log.Err("AzStorage::ReadInBuffer : Failed to read %s [%s]", path, err.Error())
		length = 0
	}

	return
}

func (az *AzStorage) WriteFile(options *internal.WriteFileOptions) (int, error) {
	err := az.storage.Write(az.ctx, options)
	err = az.handleStorageError(err)
	return len(options.Data), err
}

func (az *AzStorage) GetFileBlockOffsets(
	options internal.GetFileBlockOffsetsOptions,
) (*common.BlockOffsetList, error) {
	bol, err := az.storage.GetFileBlockOffsets(az.ctx, options.Name)
	err = az.handleStorageError(err)
	return bol, err
}

func (az *AzStorage) TruncateFile(options internal.TruncateFileOptions) error {
	log.Trace("AzStorage::TruncateFile : %s to %d bytes", options.Name, options.NewSize)
	err := az.storage.TruncateFile(az.ctx, options)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			truncateFile,
			options.Name,
			map[string]any{size: options.NewSize},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, truncateFile, (int64)(1))
	}
	return err
}

func (az *AzStorage) CopyToFile(options internal.CopyToFileOptions) error {
	log.Trace("AzStorage::CopyToFile : Read file %s", options.Name)
	err := az.storage.ReadToFile(az.ctx, options.Name, options.Offset, options.Count, options.File)
	err = az.handleStorageError(err)
	return err
}

func (az *AzStorage) CopyFromFile(options internal.CopyFromFileOptions) error {
	log.Trace("AzStorage::CopyFromFile : Upload file %s", options.Name)
	err := az.storage.WriteFromFile(az.ctx, options.Name, options.Metadata, options.File)
	err = az.handleStorageError(err)
	return err
}

// Symlink operations
func (az *AzStorage) CreateLink(options internal.CreateLinkOptions) error {
	if az.stConfig.disableSymlink {
		log.Err(
			"AzStorage::CreateLink : %s -> %s - Symlink support not enabled",
			options.Name,
			options.Target,
		)
		return syscall.ENOTSUP
	}
	log.Trace("AzStorage::CreateLink : Create symlink %s -> %s", options.Name, options.Target)
	err := az.storage.CreateLink(az.ctx, options.Name, options.Target)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			createLink,
			options.Name,
			map[string]any{target: options.Target},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, createLink, (int64)(1))
	}

	return err
}

func (az *AzStorage) ReadLink(options internal.ReadLinkOptions) (string, error) {
	if az.stConfig.disableSymlink {
		log.Err("AzStorage::ReadLink : %s - Symlink support not enabled", options.Name)
		return "", syscall.ENOENT
	}
	log.Trace("AzStorage::ReadLink : Read symlink %s", options.Name)

	// Size comes from the caller's GetAttr, so 0 means the symlink blob has no content. Linux refuses to
	// create such a link (symlink(2) fails with ENOENT for an empty target), but a symlink blob can still be
	// truncated to 0 bytes or uploaded empty with is_symlink=true. POSIX allows empty symlinks: resolving one
	// either fails with ENOENT or uses the directory containing the link, and Linux does the latter for an
	// empty readlink reply. So report an empty target rather than an error. This also keeps it away from
	// ReadBuffer, which treats a length of 0 as "download the whole blob".
	if options.Size <= 0 {
		return "", nil
	}

	// The blob content is not trusted to be small, never download more than a valid target can hold.
	data, err := az.storage.ReadBuffer(
		az.ctx,
		options.Name,
		0,
		min(options.Size, common.MaxSymlinkTargetLen),
	)
	err = az.handleStorageError(err)

	if err != nil {
		azStatsCollector.PushEvents(readLink, options.Name, nil)
		azStatsCollector.UpdateStats(stats_manager.Increment, readLink, (int64)(1))
	}

	return string(data), err
}

// Attribute operations
func (az *AzStorage) GetAttr(options internal.GetAttrOptions) (attr *internal.ObjAttr, err error) {
	//log.Trace("AzStorage::GetAttr : Get attributes of file %s", name)
	attr, err = az.storage.GetAttr(az.ctx, options.Name)
	err = az.handleStorageError(err)
	return attr, err
}

func (az *AzStorage) Chmod(options internal.ChmodOptions) error {
	log.Trace("AzStorage::Chmod : Change mod of file %s", options.Name)
	err := az.storage.ChangeMod(az.ctx, options.Name, options.Mode)
	err = az.handleStorageError(err)

	if err == nil {
		azStatsCollector.PushEvents(
			chmod,
			options.Name,
			map[string]any{mode: options.Mode.String()},
		)
		azStatsCollector.UpdateStats(stats_manager.Increment, chmod, (int64)(1))
	}

	return err
}

func (az *AzStorage) Chown(options internal.ChownOptions) error {
	log.Trace(
		"AzStorage::Chown : Change ownership of file %s to %d-%d",
		options.Name,
		options.Owner,
		options.Group,
	)
	err := az.storage.ChangeOwner(az.ctx, options.Name, options.Owner, options.Group)
	err = az.handleStorageError(err)
	return err
}

func (az *AzStorage) FlushFile(options internal.FlushFileOptions) error {
	log.Trace("AzStorage::FlushFile : Flush file %s", options.Handle.Path)
	err := az.storage.StageAndCommit(
		az.ctx,
		options.Handle.Path,
		options.Handle.CacheObj.BlockOffsetList,
	)
	err = az.handleStorageError(err)
	return err
}

func (az *AzStorage) GetCommittedBlockList(name string) (*internal.CommittedBlockList, error) {
	cbl, err := az.storage.GetCommittedBlockList(az.ctx, name)
	err = az.handleStorageError(err)
	return cbl, err
}

func (az *AzStorage) StageData(opt internal.StageDataOptions) error {
	err := az.storage.StageBlock(az.ctx, opt.Name, opt.Data, opt.Id)
	err = az.handleStorageError(err)
	return err
}

func (az *AzStorage) CommitData(opt internal.CommitDataOptions) error {
	err := az.storage.CommitBlocks(az.ctx, opt.Name, opt.List, opt.NewETag)
	err = az.handleStorageError(err)
	return err
}

// TODO : Below methods are pending to be implemented
// FlushFile(*handlemap.Handle) error

// ------------------------- Factory methods to create objects -------------------------------------------

// Constructor to create object of this component
func NewazstorageComponent() internal.Component {
	// Init the component with default config
	az := &AzStorage{
		stConfig: AzStorageConfig{
			blockSize:      0,
			maxConcurrency: 32,
			defaultTier:    getAccessTierType(""),
			authConfig: azAuthConfig{
				AuthMode: EAuthType.KEY(),
				UseHTTP:  false,
			},
		},
	}

	az.SetName(compName)
	config.AddConfigChangeEventListener(az)
	return az
}

// On init register this component to pipeline and supply your constructor
func init() {
	internal.AddComponent(compName, NewazstorageComponent)
	RegisterEnvVariables()
}
