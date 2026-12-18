/*
   Licensed under the MIT License <http://opensource.org/licenses/MIT>.

   Copyright © 2023-2026 Seagate Technology LLC and/or its Affiliates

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

package size_tracker

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/component/azstorage"
	"github.com/Seagate/cloudfuse/component/s3storage"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/Seagate/cloudfuse/internal/handlemap"
)

// Common structure for Component
type SizeTracker struct {
	internal.BaseComponent
	mountSize           *MountSize
	totalBucketCapacity uint64
	displayCapacityMb   uint64
	hardLimitEnabled    bool
}

type SizeTrackerOptions struct {
	JournalName         string `config:"journal-name"             yaml:"journal-name,omitempty"`
	TotalBucketCapacity uint64 `config:"bucket-capacity-fallback" yaml:"bucket-capacity-fallback,omitempty"`
	HardLimit           bool   `config:"hard-limit"               yaml:"hard-limit,omitempty"`
}

const compName = "size_tracker"
const blockSize = int64(4096)
const defaultJournalName = "mount_size.dat"

var _ internal.Component = &SizeTracker{}

func (st *SizeTracker) Name() string {
	return compName
}

func (st *SizeTracker) SetName(name string) {
	st.BaseComponent.SetName(name)
}

func (st *SizeTracker) SetNextComponent(nc internal.Component) {
	st.BaseComponent.SetNextComponent(nc)
}

// Start : Pipeline calls this method to start the component functionality
//
//	this shall not block the call otherwise pipeline will not start
func (st *SizeTracker) Start(ctx context.Context) error {
	log.Trace("SizeTracker::Start : Starting component %s", st.Name())
	st.mountSize.Start()
	return nil
}

// Stop : Stop the component functionality and kill all threads started
func (st *SizeTracker) Stop() error {
	log.Trace("SizeTracker::Stop : Stopping component %s", st.Name())
	_ = st.mountSize.Stop()
	return nil
}

// Configure : Pipeline will call this method after constructor so that you can read config and initialize yourself
//
//	Return failure if any config is not valid to exit the process
func (st *SizeTracker) Configure(_ bool) error {
	log.Trace("SizeTracker::Configure : %s", st.Name())

	// >> If you do not need any config parameters remove below code and return nil
	conf := SizeTrackerOptions{}
	err := config.UnmarshalKey(st.Name(), &conf)
	if err != nil {
		log.Err("SizeTracker::Configure : config error [invalid config attributes]")
		return fmt.Errorf("SizeTracker: config error [invalid config attributes]")
	}

	// TODO: document these units
	st.totalBucketCapacity = conf.TotalBucketCapacity * common.MbToBytes

	st.displayCapacityMb = conf.TotalBucketCapacity
	if st.displayCapacityMb == 0 {
		st.displayCapacityMb = common.DefaultCapacityMb
	}
	if config.IsSet("libfuse.display-capacity-mb") {
		// libfuse has already validated display-capacity-mb, so no error is possible
		_ = config.UnmarshalKey("libfuse.display-capacity-mb", &st.displayCapacityMb)
		if st.totalBucketCapacity != 0 && st.displayCapacityMb > conf.TotalBucketCapacity {
			log.Err(
				"SizeTracker::Configure : display capacity (%d MB) exceeds total bucket capacity (%d MB)",
				st.displayCapacityMb,
				conf.TotalBucketCapacity,
			)
			return fmt.Errorf(
				"SizeTracker: invalid configuration [size_tracker.bucket-capacity-fallback (%d MB)"+
					" cannot be less than libfuse.display-capacity-mb (%d MB)]",
				conf.TotalBucketCapacity,
				st.displayCapacityMb,
			)
		}
	}

	st.hardLimitEnabled = conf.HardLimit
	if st.hardLimitEnabled {
		var lazyWrite bool
		_ = config.UnmarshalKey("lazy-write", &lazyWrite)
		if lazyWrite {
			log.Err("SizeTracker::Configure : hard-limit is incompatible with lazy-write")
			return fmt.Errorf(
				"Invalid configuration: size_tracker.hard-limit incompatible with lazy-write",
			)
		}
		if st.totalBucketCapacity == 0 {
			log.Warn(
				"SizeTracker::Configure : hard-limit enabled but bucket-capacity-fallback is not set",
			)
		}
	}

	journalName := defaultJournalName
	if config.IsSet(compName + ".journal-name") {
		journalName = conf.JournalName
	} else if config.IsSet("s3storage") {
		s3conf := s3storage.Options{}
		if err := config.UnmarshalKey("s3storage", &s3conf); err == nil {
			sanitizedName := common.SanitizeName(s3conf.BucketName + "-" + s3conf.PrefixPath)
			if sanitizedName != "-" {
				journalName = sanitizedName + ".dat"
			}
		}
	} else if config.IsSet("azstorage") {
		azconf := azstorage.AzStorageOptions{}
		if err := config.UnmarshalKey("azstorage", &azconf); err == nil {
			sanitizedName := common.SanitizeName(azconf.Container + "-" + azconf.PrefixPath)
			if sanitizedName != "-" {
				journalName = sanitizedName + ".dat"
			}
		}
	}

	st.mountSize, err = CreateSizeJournal(journalName)
	return err
}

func (st *SizeTracker) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.LevelOne()
}

// OnConfigChange : If component has registered, on config file change this method is called
func (st *SizeTracker) OnConfigChange() {
}

func (st *SizeTracker) RenameDir(options internal.RenameDirOptions) error {
	// Rename dir should not allow renaming files into a directory that already exists so we should not
	// need to update the size here.
	return st.NextComponent().RenameDir(options)
}

// File operations
func (st *SizeTracker) CreateFile(options internal.CreateFileOptions) (*handlemap.Handle, error) {
	log.Trace("SizeTracker::CreateFile : %s", options.Name)
	attr, getAttrErr := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Name})

	handle, err := st.NextComponent().CreateFile(options)

	// File already exists but create succeeded so remove old file size
	if err == nil && getAttrErr == nil {
		st.mountSize.Add(-attr.Size)
	}

	return handle, err
}

func (st *SizeTracker) DeleteFile(options internal.DeleteFileOptions) error {
	log.Trace("SizeTracker::DeleteFile : %s", options.Name)
	attr, getAttrErr := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Name})

	err := st.NextComponent().DeleteFile(options)

	if err == nil && getAttrErr == nil {
		st.mountSize.Add(-attr.Size)
	}

	return err
}

func (st *SizeTracker) RenameFile(options internal.RenameFileOptions) error {
	log.Trace("SizeTracker::RenameFile : %s->%s", options.Src, options.Dst)
	dstAttr, dstErr := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Dst})

	err := st.NextComponent().RenameFile(options)

	// If dst already exists and rename succeeds, remove overwritten dst size
	if dstErr == nil && err == nil {
		st.mountSize.Add(-dstAttr.Size)
	}

	return err
}

func (st *SizeTracker) checkCapacityDelta(delta int64) error {
	if !st.hardLimitEnabled || st.totalBucketCapacity == 0 || delta <= 0 {
		return nil
	}
	current := st.mountSize.GetSize()
	if current >= st.totalBucketCapacity {
		return syscall.ENOSPC
	}
	remaining := st.totalBucketCapacity - current
	if uint64(delta) > remaining {
		return syscall.ENOSPC
	}
	return nil
}

func (st *SizeTracker) WriteFile(options *internal.WriteFileOptions) (int, error) {
	var oldSize int64
	attr, getAttrErr1 := st.NextComponent().
		GetAttr(internal.GetAttrOptions{Name: options.Handle.Path})
	if getAttrErr1 == nil {
		oldSize = attr.Size
	} else {
		log.Err(
			"SizeTracker::WriteFile : Unable to get attr for file %s. Current tracked size is invalid. Error: : %v",
			options.Handle.Path,
			getAttrErr1,
		)
	}

	newSize := max(oldSize, options.Offset+int64(len(options.Data)))
	diff := newSize - oldSize
	if err := st.checkCapacityDelta(diff); err != nil {
		return 0, err
	}
	bytesWritten, err := st.NextComponent().WriteFile(options)
	if err != nil {
		return bytesWritten, err
	}
	// File already exists and WriteFile succeeded subtract difference in file size
	st.mountSize.Add(diff)

	return bytesWritten, nil
}

func (st *SizeTracker) TruncateFile(options internal.TruncateFileOptions) error {
	log.Trace("SizeTracker::TruncateFile : %s to %dB", options.Name, options.NewSize)
	var origSize int64
	attr, getAttrErr := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Name})
	if getAttrErr == nil {
		origSize = attr.Size
	} else if !os.IsNotExist(getAttrErr) {
		log.Err(
			"SizeTracker::TruncateFile : %s GetAttr failed. Here's why: %v",
			options.Name,
			getAttrErr,
		)
	}

	if err := st.checkCapacityDelta(options.NewSize - origSize); err != nil {
		return err
	}

	err := st.NextComponent().TruncateFile(options)
	if err != nil {
		return err
	}

	// subtract difference in file size
	st.mountSize.Add(options.NewSize - origSize)
	return nil
}

func (st *SizeTracker) CopyFromFile(options internal.CopyFromFileOptions) error {
	log.Trace("SizeTracker::CopyFromFile : %s", options.Name)
	var origSize int64
	attr, err := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Name})
	if err == nil {
		origSize = attr.Size
	}

	fileInfo, statErr := options.File.Stat()
	if statErr == nil {
		if err := st.checkCapacityDelta(fileInfo.Size() - origSize); err != nil {
			return err
		}
	}

	err = st.NextComponent().CopyFromFile(options)
	if err != nil {
		return err
	}
	if statErr == nil {
		st.mountSize.Add(fileInfo.Size() - origSize)
	}
	return nil
}

// Filesystem level operations
func (st *SizeTracker) StatFs() (*common.Statfs_t, bool, error) {
	log.Trace("SizeTracker::StatFs")

	usedBlocks := st.mountSize.GetSize() / uint64(blockSize)
	displayCapacityBlocks := st.displayCapacityMb * common.MbToBytes / uint64(blockSize)
	totalBlocks := max(displayCapacityBlocks, usedBlocks)
	freeBlocks := totalBlocks - usedBlocks

	stat := common.Statfs_t{
		Blocks:  totalBlocks,
		Bavail:  freeBlocks,
		Bfree:   freeBlocks,
		Bsize:   blockSize,
		Ffree:   1e9,
		Files:   1e9,
		Frsize:  blockSize,
		Namemax: 255,
	}

	log.Info(
		"SizeTracker::StatFs : responding with free=%d avail=%d blocks=%d (bsize=%d)",
		stat.Bfree,
		stat.Bavail,
		stat.Blocks,
		stat.Bsize,
	)

	return &stat, true, nil
}

func (st *SizeTracker) CommitData(opt internal.CommitDataOptions) error {
	log.Trace("SizeTracker::CopyFromFile : %s", opt.Name)
	var origSize int64
	attr, err := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: opt.Name})
	if err == nil {
		origSize = attr.Size
	} else {
		log.Err(
			"SizeTracker::CommitData : Unable to get attr for file %s. Current tracked size is invalid. Error: : %v",
			opt.Name,
			err,
		)
	}

	err = st.NextComponent().CommitData(opt)
	if err != nil {
		return err
	}

	var newSize int64
	attr, err = st.NextComponent().GetAttr(internal.GetAttrOptions{Name: opt.Name})
	if err == nil {
		newSize = attr.Size
	} else {
		log.Err(
			"SizeTracker::CommitData : Unable to get attr for file %s. Current tracked size is invalid. Error: : %v",
			opt.Name,
			err,
		)
	}

	st.mountSize.Add(newSize - origSize)

	return nil
}

func (st *SizeTracker) CreateLink(options internal.CreateLinkOptions) error {
	log.Trace("SizeTracker::CreateLink : %s", options.Name)
	var origSize int64
	attr, err := st.NextComponent().GetAttr(internal.GetAttrOptions{Name: options.Name})
	if err == nil {
		origSize = attr.Size
	}

	err = st.NextComponent().CreateLink(options)
	if err != nil {
		return err
	}

	newSize := int64(len(options.Target))
	st.mountSize.Add(newSize - origSize)

	return nil
}

// ------------------------- Factory -------------------------------------------

// Pipeline will call this method to create your object, initialize your variables here
// << DO NOT DELETE ANY AUTO GENERATED CODE HERE >>
func NewSizeTrackerComponent() internal.Component {
	comp := &SizeTracker{}
	comp.SetName(compName)
	return comp
}

// On init register this component to pipeline and supply your constructor
func init() {
	internal.AddComponent(compName, NewSizeTrackerComponent)
}
