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
	"encoding/gob"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/cache_size"
	"github.com/Seagate/cloudfuse/common/log"
)

type lruNode struct {
	sync.RWMutex
	next    *lruNode
	prev    *lruNode
	usage   atomic.Int64
	deleted atomic.Bool
	name    string
}

type lruPolicy struct {
	sync.Mutex

	// wait group for stopping the go-routines gracefully.
	wg sync.WaitGroup

	cachePolicyConfig

	nodeMap sync.Map // uses os.Separator (filepath.Join)

	head       *lruNode
	currMarker *lruNode
	lastMarker *lruNode

	// Channel to close main channel select loop
	closeSignal         chan int
	closeSignalValidate chan int

	// Channel to contain files that are in use so push them up in lru list
	validateChan chan string

	// Channel to check disk usage is within the limits configured or not
	diskUsageMonitor <-chan time.Time

	// Channel to check for file eviction based on file-cache timeout
	cacheTimeoutMonitor <-chan time.Time
}

type pendingOpSnapshot struct {
	IsDir      bool
	IsDeletion bool
}

// lruPolicySnapshot represents the *persisted state* of lruPolicy.
// It contains only the fields that need to be saved, and they are exported.
type lruPolicySnapshot struct {
	NodeList           []string                     // Just node names, *without their fc.tmp prefix*, in linked list order
	SyncPendingFlags   []bool                       // whether each file in NodeList belongs in the pendingOps map (kept for backward compat)
	CurrMarkerPosition uint64                       // Node index of currMarker
	LastMarkerPosition uint64                       // Node index of lastMarker
	PendingOps         map[string]pendingOpSnapshot // Complete pendingOps map with full flags
}

const (
	// Check for disk usage in below number of minutes
	DiskUsageCheckInterval = 1
	// Correct drift in the tracked cache usage by measuring the disk at most this often
	reconcileUsageInterval = 5 * time.Minute
	// Cache snapshot relative filepath
	snapshotPath = ".fileCacheSnapshot.gob"
)

// Retry deleting evicted files whose lock was busy after this interval.
var purgeRetryInterval = 250 * time.Millisecond

var _ cachePolicy = &lruPolicy{}

func NewLRUPolicy(cfg cachePolicyConfig) cachePolicy {
	if cfg.cacheSize == nil {
		cfg.cacheSize = cache_size.NewTracker(reconcileUsageInterval, cfg.tmpPath)
	}
	obj := &lruPolicy{
		cachePolicyConfig: cfg,
		head:              nil,
		currMarker: &lruNode{
			name: "__",
		},
		lastMarker: &lruNode{
			name: "##",
		},
	}
	obj.currMarker.usage.Store(-1)
	obj.lastMarker.usage.Store(-1)

	return obj
}

func (p *lruPolicy) StartPolicy() error {
	log.Trace("lruPolicy::StartPolicy")
	p.currMarker.prev = nil
	p.currMarker.next = p.lastMarker
	p.lastMarker.prev = p.currMarker
	p.lastMarker.next = nil
	p.head = p.currMarker
	gob.Register(lruPolicySnapshot{})
	gob.Register(pendingOpSnapshot{})
	snapshot, err := readSnapshotFromFile(p.tmpPath)
	if err == nil && snapshot != nil {
		p.loadSnapshot(snapshot)
	}

	p.closeSignal = make(chan int)
	p.closeSignalValidate = make(chan int)
	p.validateChan = make(chan string, 10000)

	// Seed the usage tracker. If this fails, tracking still works for changes made from now on.
	if err = p.cacheSize.Reconcile(); err != nil {
		log.Err("lruPolicy::StartPolicy : failed to measure cache usage [%v]", err)
	}
	p.diskUsageMonitor = time.Tick(time.Duration(DiskUsageCheckInterval * time.Minute))

	log.Info("lruPolicy::StartPolicy : Policy set with %v timeout", p.cacheTimeout)

	// start the timeout monitor
	p.cacheTimeoutMonitor = time.Tick(time.Duration(p.cacheTimeout) * time.Second)

	p.wg.Add(2)
	go p.clearCache()
	go p.asyncCacheValid()

	return nil

}

func (p *lruPolicy) ShutdownPolicy() error {
	log.Trace("lruPolicy::ShutdownPolicy")
	p.closeSignal <- 1
	p.closeSignalValidate <- 1
	// wait for all go-routines to stop.
	p.wg.Wait()
	return p.createSnapshot().writeToFile(p.tmpPath)
}

func (p *lruPolicy) createSnapshot() *lruPolicySnapshot {
	log.Trace("lruPolicy::saveSnapshot")
	var snapshot lruPolicySnapshot
	var index uint64
	p.Lock()
	defer p.Unlock()
	// walk the list and write the entries into a SerializableLRUPolicy

	for current := p.head; current != nil; current = current.next {
		// check for and remove the prefix (which should always be present)
		switch {
		case current == p.currMarker:
			snapshot.CurrMarkerPosition = index
		case current == p.lastMarker:
			snapshot.LastMarkerPosition = index
		case strings.HasPrefix(current.name, p.tmpPath):
			relName := current.name[len(p.tmpPath):]
			snapshot.NodeList = append(snapshot.NodeList, relName)
			objName := common.NormalizeObjectName(relName[1:])
			_, isPending := p.pendingOps.Load(objName)
			snapshot.SyncPendingFlags = append(snapshot.SyncPendingFlags, isPending)
		default:
			log.Err("lruPolicy::saveSnapshot : %s Ignoring unrecognized cache path", current.name)
		}
		index++
	}

	// Capture complete pendingOps map for reliable restoration
	snapshot.PendingOps = make(map[string]pendingOpSnapshot)
	p.pendingOps.Range(func(key, value any) bool {
		flags := value.(pendingFlags)
		snapshot.PendingOps[key.(string)] = pendingOpSnapshot{
			IsDir:      flags.isDir,
			IsDeletion: flags.isDeletion,
		}
		return true
	})

	return &snapshot
}

func (p *lruPolicy) loadSnapshot(snapshot *lruPolicySnapshot) {
	if snapshot == nil {
		return
	}
	p.Lock()
	defer p.Unlock()
	// Restore pendingOps from new field if available, otherwise fall back to old method
	loadPendingOps := false
	if len(snapshot.PendingOps) > 0 {
		for key, value := range snapshot.PendingOps {
			p.pendingOps.Store(key, pendingFlags{isDir: value.IsDir, isDeletion: value.IsDeletion})
		}
	} else {
		// Backward compatibility: use SyncPendingFlags if PendingOps is not available
		loadPendingOps = len(snapshot.NodeList) == len(snapshot.SyncPendingFlags)
	}

	// walk the slice and write the entries into the policy
	// remember that the markers are actual nodes, with indices preceding the item at the same NodeList index
	nodeIndex := 0
	nextNode := p.head
	tail := p.lastMarker
	for i, v := range snapshot.NodeList {
		fullPath := filepath.Join(p.tmpPath, v)
		// populate pendingOps
		if loadPendingOps && snapshot.SyncPendingFlags[i] {
			objName := v[1:]
			p.pendingOps.Store(objName, pendingFlags{})
		}
		// recreate the node
		newNode := &lruNode{
			name:    fullPath,
			next:    nil,
			prev:    nil,
			usage:   atomic.Int64{},
			deleted: atomic.Bool{},
		}
		p.nodeMap.Store(fullPath, newNode)
		// let markers stay in place
		if nodeIndex == int(snapshot.CurrMarkerPosition) {
			nextNode = nextNode.next
			nodeIndex++
		}
		if nodeIndex == int(snapshot.LastMarkerPosition) {
			nextNode = nextNode.next
			nodeIndex++
		}
		// find prevNode
		prevNode := tail
		if nextNode != nil {
			prevNode = nextNode.prev
		}
		// set newNode's pointers
		newNode.prev = prevNode
		newNode.next = nextNode
		// set surrounding pointers
		if nextNode != nil {
			nextNode.prev = newNode
		}
		if prevNode != nil {
			prevNode.next = newNode
		}
		// adjust the head and tail
		if p.head == nextNode {
			p.head = newNode
		}
		if tail == prevNode {
			tail = newNode
		}
		nodeIndex++
	}
}

func (ss *lruPolicySnapshot) writeToFile(tmpPath string) error {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	err := enc.Encode(ss)
	if err != nil {
		log.Crit("lruPolicy::ShutdownPolicy : Failed to encode policy snapshot")
		return err
	}
	return os.WriteFile(filepath.Join(tmpPath, snapshotPath), buf.Bytes(), 0644)
}

func readSnapshotFromFile(tmpPath string) (*lruPolicySnapshot, error) {
	fullSnapshotPath := filepath.Join(tmpPath, snapshotPath)
	defer os.Remove(fullSnapshotPath)
	snapshotData, err := os.ReadFile(fullSnapshotPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Crit(
				"lruPolicy::readSnapshotFromFile : Failed to read snapshot file. Here's why: %v",
				err,
			)
		}
		return nil, err
	}
	var snapshot lruPolicySnapshot
	dec := gob.NewDecoder(bytes.NewReader(snapshotData))
	err = dec.Decode(&snapshot)
	if err != nil {
		log.Crit(
			"lruPolicy::readSnapshotFromFile : Failed to decode snapshot data. Here's why: %v",
			err,
		)
		return nil, err
	}
	return &snapshot, nil
}

func (p *lruPolicy) UpdateConfig(c cachePolicyConfig) error {
	log.Trace("lruPolicy::UpdateConfig")
	p.maxSizeMB = c.maxSizeMB
	p.highThreshold = c.highThreshold
	p.lowThreshold = c.lowThreshold
	p.maxEviction = c.maxEviction
	p.policyTrace = c.policyTrace
	return nil
}

func (p *lruPolicy) CacheValid(name string) {
	_, found := p.nodeMap.Load(name)
	if !found {
		p.cacheValidate(name, true)
	} else {
		p.validateChan <- name
	}
}

// file must be locked before calling this function
func (p *lruPolicy) CachePurge(name string) {
	log.Trace("lruPolicy::CachePurge : %s", name)

	p.removeNode(name)
	err := deleteFile(name, p.cacheSize)
	if err != nil && !os.IsNotExist(err) {
		log.Err("lruPolicy::CachePurge : failed to delete local file %s. Here's why: %v", name, err)
	}
}

func (p *lruPolicy) IsCached(name string) bool {
	val, found := p.nodeMap.Load(name)
	return found && !val.(*lruNode).deleted.Load()
}

func (p *lruPolicy) Name() string {
	return "lru"
}

// On validate name of the file was pushed on this channel so now update the LRU list
func (p *lruPolicy) asyncCacheValid() {
	defer p.wg.Done()
	for {
		select {
		case name := <-p.validateChan:
			// validateChan only gets names that are already cached
			// if the file is not in the map anymore, then it was deleted,
			// so call cacheValidate with create=false (don't resurrect deleted nodes)
			p.cacheValidate(name, false)

		case <-p.closeSignalValidate:
			return
		}
	}
}

func (p *lruPolicy) cacheValidate(name string, create bool) {

	var val any
	if create {
		// get existing entry, or if it doesn't exist then
		//  write a new one and return it
		val, _ = p.nodeMap.LoadOrStore(name, &lruNode{
			name: name,
			next: nil,
			prev: nil,
		})
	} else {
		// get existing entry, and quit if missing
		var found bool
		val, found = p.nodeMap.Load(name)
		if !found {
			return
		}
	}
	node := val.(*lruNode)

	// protect node data
	node.deleted.Store(false)
	node.usage.Add(1)

	// protect the LRU
	p.Lock()
	defer p.Unlock()

	// put node at head of linked list
	if node == p.head {
		return
	}
	p.extractNode(node)
	p.setHead(node)
}

// For all other timer based activities we check the stuff here
func (p *lruPolicy) clearCache() {
	log.Trace("lruPolicy::ClearCache")
	defer p.wg.Done()

	// Files whose lock was busy wait here and are retried only when the timer fires, so new
	// requests do not rescan them. The timer runs only while files are waiting.
	busy := make(map[string]struct{})
	var retry <-chan time.Time

	for {
		select {
		case <-p.cacheTimeoutMonitor:
			log.Trace("lruPolicy::Clear-timeout monitor")
			// File cache timeout has hit so delete all unused files for past N seconds
			p.updateMarker()
			p.printNodes()
			waitForRetry(busy, p.deleteExpiredNodes())

		case <-retry:
			retry = nil
			for name := range busy {
				if p.deleteItem(name) {
					delete(busy, name)
				}
			}

		case <-p.diskUsageMonitor:
			// File cache timeout has not occurred so just monitor the cache usage
			cleanupCount := 0
			if err := p.cacheSize.Reconcile(); err != nil {
				log.Err("lruPolicy::ClearCache : failed to measure cache usage [%v]", err)
			}
			pUsage := getUsagePercentage(p.cacheSize, p.maxSizeMB)
			if pUsage > p.highThreshold {
				continueDeletion := true
				for continueDeletion {
					log.Info(
						"lruPolicy::ClearCache : High threshold reached %f > %f",
						pUsage,
						p.highThreshold,
					)

					cleanupCount++
					p.updateMarker()
					p.printNodes()
					waitForRetry(busy, p.deleteExpiredNodes())

					pUsage := getUsagePercentage(p.cacheSize, p.maxSizeMB)
					if pUsage < p.lowThreshold || cleanupCount >= 3 {
						log.Info(
							"lruPolicy::ClearCache : Threshold stabilized %f > %f",
							pUsage,
							p.lowThreshold,
						)
						continueDeletion = false
					}
				}
			}

		case <-p.closeSignal:
			return
		}

		if len(busy) > 0 && retry == nil {
			retry = time.After(purgeRetryInterval)
		}
	}
}

// waitForRetry adds files that could not be deleted because their lock was busy to the retry set.
func waitForRetry(busy map[string]struct{}, names []string) {
	for _, name := range names {
		busy[name] = struct{}{}
	}
}

func (p *lruPolicy) removeNode(name string) {
	log.Trace("lruPolicy::removeNode : %s", name)

	var node *lruNode = nil

	val, found := p.nodeMap.LoadAndDelete(name)
	if !found || val == nil {
		return
	}

	p.Lock()
	defer p.Unlock()

	node = val.(*lruNode)
	node.deleted.Store(true)

	p.extractNode(node)
}

func (p *lruPolicy) updateMarker() {
	log.Trace("lruPolicy::updateMarker")

	p.Lock()
	p.extractNode(p.lastMarker)
	p.setHead(p.lastMarker)
	p.lastMarker, p.currMarker = p.currMarker, p.lastMarker
	p.Unlock()
}

func (p *lruPolicy) extractNode(node *lruNode) {
	// remove the node from its position in the list

	// head case
	if node == p.head {
		p.head = node.next
	}

	if node.next != nil {
		node.next.prev = node.prev
	}
	if node.prev != nil {
		node.prev.next = node.next
	}

	node.prev = nil
	node.next = nil
}

func (p *lruPolicy) setHead(node *lruNode) {
	// insert node at the head
	node.prev = nil
	node.next = p.head
	p.head.prev = node
	p.head = node
}

// deleteExpiredNodes evicts expired files. It returns the files that could not be deleted because their
// lock was busy, so the caller can retry them later.
func (p *lruPolicy) deleteExpiredNodes() (busy []string) {
	log.Debug("lruPolicy::deleteExpiredNodes : Starts")

	p.Lock()
	if p.lastMarker.next == nil {
		p.Unlock()
		return nil
	}

	delItems := make([]*lruNode, 0, p.maxEviction)
	count := uint32(0)

	node := p.lastMarker.next
	p.lastMarker.next = nil

	if node != nil {
		node.prev = nil
	}

	for ; node != nil && count < p.maxEviction; node = node.next {
		objName := common.NormalizeObjectName(strings.TrimPrefix(node.name, p.tmpPath))
		if objName[0] == '/' {
			objName = objName[1:]
		}
		if _, syncPending := p.pendingOps.Load(objName); syncPending {
			continue
		}

		delItems = append(delItems, node)
		node.deleted.Store(true)
		count++
	}

	if count >= p.maxEviction {
		log.Debug("lruPolicy::DeleteExpiredNodes : Max deletion count hit")
	}

	p.lastMarker.next = node
	if node != nil {
		node.prev = p.lastMarker
	}
	// Detach the evicted batch from the nodes that remain. Otherwise, extracting the last evicted
	// node (e.g. when it is used again) would overwrite the back link of the first remaining node.
	if len(delItems) > 0 {
		delItems[len(delItems)-1].next = nil
	}
	p.Unlock()

	log.Debug("lruPolicy::deleteExpiredNodes : List generated %d items", count)

	for _, item := range delItems {
		item.Lock()
		restored := !item.deleted.Load()
		if !restored {
			p.nodeMap.Delete(item.name)
			if !p.deleteItem(item.name) {
				busy = append(busy, item.name)
			}
		}
		item.Unlock()
	}

	log.Debug("lruPolicy::deleteExpiredNodes : Ends")
	return busy
}

// deleteItem never waits for a file lock, so a long upload or download cannot stall eviction.
// It returns false if the lock is busy and deletion must be retried.
func (p *lruPolicy) deleteItem(name string) bool {
	log.Trace("lruPolicy::deleteItem : Deleting %s", name)

	objName := common.NormalizeObjectName(strings.TrimPrefix(name, p.tmpPath))
	if objName == "" {
		log.Err(
			"lruPolicy::DeleteItem : Empty file name formed name : %s, tmpPath : %s",
			name,
			p.tmpPath,
		)
		return true
	}

	if objName[0] == '/' {
		objName = objName[1:]
	}

	flock := p.fileLocks.Get(objName)
	if !flock.TryLock() {
		log.Debug("lruPolicy::DeleteItem : File is busy %s", objName)
		return false
	}
	defer flock.Unlock()

	// check if the file has been marked valid again after removeNode was called
	_, found := p.nodeMap.Load(name)
	if found {
		log.Warn("lruPolicy::DeleteItem : File marked valid %s", objName)
		return true
	}

	// Check if there are any open handles to this file or not
	if flock.Count() > 0 {
		log.Warn("lruPolicy::DeleteItem : File in use %s", name)
		p.CacheValid(name)
		return true
	}

	// check if the file is pending upload (it was modified offline)
	if _, syncPending := p.pendingOps.Load(objName); syncPending {
		log.Warn("lruPolicy::DeleteItem : %s File is not synchronized to cloud storage", name)
		p.CacheValid(name)
		return true
	}

	// There are no open handles for this file so it's safe to remove this
	// Check if the file exists first, since this is often the second time we're calling deleteFile
	_, err := os.Stat(name)
	if err != nil && os.IsNotExist(err) {
		// file was already deleted - this is normal
		return true
	}
	err = deleteFile(name, p.cacheSize)
	if err != nil && !os.IsNotExist(err) {
		log.Err("lruPolicy::DeleteItem : failed to delete local file %s [%s]", name, err.Error())
	}

	// File was deleted so try clearing its parent directory
	// TODO: Delete directories up the path recursively that are "safe to delete". Ensure there is no race between this code and code that creates directories (like OpenFile)
	// This might require something like hierarchical locking.
	return true
}

func (p *lruPolicy) printNodes() {
	if !p.policyTrace {
		return
	}

	node := p.head

	var count = 0
	log.Debug("lruPolicy::printNodes : Starts")

	for ; node != nil; node = node.next {
		log.Debug(" ==> (%d) %s", count, node.name)
		count++
	}

	log.Debug("lruPolicy::printNodes : Ends")
}
