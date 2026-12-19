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

package attr_cache

import (
	"container/list"
	"os"
	"sync/atomic"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/internal"
)

// Flags represented in BitMap for various flags in the attr cache item
const (
	AttrFlagUnknown uint64 = iota
	AttrFlagExists
	// when using S3, directories with no objects are not represented in cloud storage
	AttrFlagNotInCloud
)

// one cached StreamDir response
type listCacheSegment struct {
	entries   []*internal.ObjAttr
	nextToken string
	cachedAt  time.Time
}

// attrCacheItem : Structure of each item in attr cache
type attrCacheItem struct {
	attr      *internal.ObjAttr
	cachedAt  time.Time
	listCache map[string]listCacheSegment
	attrFlag  common.BitMap64
	children  map[string]*attrCacheItem
	parent    *attrCacheItem
	leafElem  *list.Element

	listingComplete bool
	prefetchMisses  atomic.Uint32 // misses since the last prefetch
	prefetchToken   string        // next page to prefetch
	prefetchStart   time.Time     // when the current token chain began
}

// all cache entries are organized into this structure
type cacheTreeMap struct {
	cacheMap map[string]*attrCacheItem
	leaves   *list.List // evictable leaf items ordered MRU (front) to LRU (back)
	maxFiles int
}

// type passed to insert
type insertOptions struct {
	attr        *internal.ObjAttr
	exists      bool
	cachedAt    time.Time
	fromDirList bool
}

// initialize the cache data structure
func newCacheTreeMap(maxFiles int) *cacheTreeMap {
	cacheMap := map[string]*attrCacheItem{
		"": newAttrCacheItem(internal.CreateObjAttrDir(""), true, time.Now()),
	}
	return &cacheTreeMap{
		cacheMap: cacheMap,
		leaves:   list.New(),
		maxFiles: maxFiles,
	}
}

func newAttrCacheItem(attr *internal.ObjAttr, exists bool, cachedAt time.Time) *attrCacheItem {
	item := &attrCacheItem{
		attr:     attr,
		attrFlag: 0,
		cachedAt: cachedAt,
	}
	if exists {
		item.attrFlag.Set(AttrFlagExists)
	}
	return item
}

// get returns the cached item for path, promoting leaf entries to MRU.
func (ctm *cacheTreeMap) get(path string) (item *attrCacheItem, found bool) {
	item, found = ctm.cacheMap[internal.TruncateDirName(path)]
	if found && item.leafElem != nil {
		ctm.leaves.MoveToFront(item.leafElem)
	}
	return item, found
}

// insert a new attrCacheItem and return a handle to it
func (ctm *cacheTreeMap) insert(options insertOptions) *attrCacheItem {
	if options.attr == nil {
		return nil
	}
	if options.attr.Path == "" {
		log.Warn("AttrCache::insert : Attempted to insert root directory")
		return nil
	}
	newItem := newAttrCacheItem(options.attr, options.exists, options.cachedAt)
	ctm.insertItem(newItem, options.fromDirList)
	ctm.evictIfNeeded()
	return newItem
}

// use efficient (bottom-up) recursion to add an item to the cache
func (ctm *cacheTreeMap) insertItem(newItem *attrCacheItem, fromDirList bool) {
	// find the parent
	path := internal.TruncateDirName(newItem.attr.Path)
	parentPath := getParentDir(path)
	parentItem, parentFound := ctm.get(parentPath)
	// if there is no parent, create one and add it
	if !parentFound || (!parentItem.exists() && newItem.exists()) {
		newParentAttr := internal.CreateObjAttrDir(parentPath)
		parentItem = newAttrCacheItem(newParentAttr, newItem.exists(), newItem.cachedAt)
		// recurse
		ctm.insertItem(parentItem, fromDirList)
	}
	// add the parent to this item
	newItem.parent = parentItem
	// if this changes the parent directory's contents
	// invalidate the parent's listing cache
	if !fromDirList && newItem.exists() {
		parentItem.listCache = nil
	}
	// update LRU
	ctm.removeLeaf(parentItem)
	oldItem, _ := ctm.cacheMap[path]
	ctm.removeLeaf(oldItem)
	newItem.leafElem = ctm.leaves.PushFront(newItem)
	// add the new item to the tree and the map
	if parentItem.children == nil {
		parentItem.children = make(map[string]*attrCacheItem)
	}
	parentItem.children[newItem.attr.Name] = newItem
	ctm.cacheMap[path] = newItem
}

func (ctm *cacheTreeMap) removeLeaf(item *attrCacheItem) {
	if item != nil && item.leafElem != nil {
		ctm.leaves.Remove(item.leafElem)
		item.leafElem = nil
	}
}

// evictIfNeeded evicts LRU leaf entries until entry count <= maxFiles.
func (ctm *cacheTreeMap) evictIfNeeded() {
	for e := ctm.leaves.Back(); e != nil && len(ctm.cacheMap) > ctm.maxFiles; {
		prev := e.Prev()
		if item := e.Value.(*attrCacheItem); item.isInCloud() {
			ctm.evictLeaf(item)
		}
		e = prev
	}
}

func (ctm *cacheTreeMap) evictLeaf(victim *attrCacheItem) {
	ctm.removeLeaf(victim)
	delete(ctm.cacheMap, internal.TruncateDirName(victim.attr.Path))
	parent := victim.parent
	if parent == nil {
		return
	}
	if victim.exists() {
		parent.listCache = nil
		parent.listingComplete = false
	}
	delete(parent.children, victim.attr.Name)
	if !parent.isRoot() && len(parent.children) == 0 {
		parent.leafElem = ctm.leaves.PushBack(parent)
	}
}

func (ctm *cacheTreeMap) getCachedParent(name string) (*attrCacheItem, bool) {
	if name == "" {
		return nil, false
	}
	parent := getParentDir(name)
	item, found := ctm.get(parent)
	if !found {
		// drill up recursively
		return ctm.getCachedParent(parent)
	}
	return item, found
}

func (value *attrCacheItem) exists() bool {
	return value.attrFlag.IsSet(AttrFlagExists)
}

// TODO: don't return true for deleted files.
func (value *attrCacheItem) isInCloud() bool {
	return !value.attrFlag.IsSet(AttrFlagNotInCloud)
}

func (value *attrCacheItem) isRoot() bool {
	return value.attr.Path == ""
}

func (value *attrCacheItem) markDeleted(deletedTime time.Time) {
	// don't allow the root directory to be deleted
	if value.isRoot() {
		log.Warn("AttrCache::markDeleted : Attempted to delete root directory")
		return
	}
	// don't do work that's already done
	if !value.exists() {
		return
	}
	// recurse
	for _, val := range value.children {
		val.markDeleted(deletedTime)
	}
	// invalidate the parent's listing cache
	if value.parent == nil {
		log.Warn("AttrCache::markDeleted : %s has no pointer to its parent", value.attr.Path)
	} else {
		value.parent.listCache = nil
	}
	// update flags and timestamp
	value.attrFlag.Clear(AttrFlagExists)
	value.attrFlag.Clear(AttrFlagNotInCloud)
	value.cachedAt = deletedTime
}

func (value *attrCacheItem) markInCloud(inCloud bool) {
	// never mark the root as not in cloud
	if value.isRoot() && !inCloud {
		log.Warn("AttrCache::markInCloud : Attempted to mark root directory as not in cloud")
		return
	}
	// this is only relevant for directories
	if !value.attr.IsDir() {
		return
	}
	// update the flag
	if inCloud {
		value.attrFlag.Clear(AttrFlagNotInCloud)
	} else {
		value.attrFlag.Set(AttrFlagNotInCloud)
	}
}

func (value *attrCacheItem) setSize(size int64, changedAt time.Time) {
	value.attr.Mtime = changedAt
	value.attr.Ctime = changedAt
	value.attr.Size = size
	value.cachedAt = changedAt
}

func (value *attrCacheItem) touchModifyAndChangeTimes(changedAt time.Time) {
	if value == nil || !value.exists() {
		return
	}
	value.attr.Mtime = changedAt
	value.attr.Ctime = changedAt
	value.cachedAt = changedAt
}

func (value *attrCacheItem) setMode(mode os.FileMode) {
	currentType := value.attr.Mode & os.ModeType
	if currentType == 0 {
		currentType = mode & os.ModeType
	}
	modeBits := mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	value.attr.Mode = currentType | modeBits
	value.attr.Flags.Clear(internal.PropFlagModeDefault)
	value.attr.Ctime = time.Now()
	value.cachedAt = time.Now()
}
