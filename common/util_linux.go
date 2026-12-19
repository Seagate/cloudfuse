//go:build linux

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

package common

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// NotifyMountToParent : Send a signal to parent process about successful mount
func NotifyMountToParent() error {
	if !ForegroundMount {
		ppid := unix.Getppid()
		if ppid > 1 {
			if err := unix.Kill(ppid, unix.SIGUSR2); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("failed to get parent pid, received : %v", ppid)
		}
	}

	return nil
}

var duPath []string = []string{
	"/usr/bin/du",
	"/usr/local/bin/du",
	"/usr/sbin/du",
	"/usr/local/sbin/du",
	"/sbin/du",
	"/bin/du",
}
var selectedDuPath string = ""

// GetUsage: The current disk usage in bytes
func GetUsage(path string) (float64, error) {
	var out bytes.Buffer

	if selectedDuPath == "" {
		selectedDuPath = "-"
		for _, dup := range duPath {
			_, err := os.Stat(dup)
			if err == nil {
				selectedDuPath = dup
				break
			}
		}
	}

	if selectedDuPath == "-" {
		return 0, fmt.Errorf("failed to find du")
	}

	// du - estimates file space usage
	// https://man7.org/linux/man-pages/man1/du.1.html
	// Note: We cannot just pass -BM as a parameter here since it will result in less accurate estimates of the size of the path
	// (i.e. du will round up to 1M if the path is smaller than 1M).
	cmd := exec.Command(selectedDuPath, "-sb", path)
	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return 0, err
	}

	size, _, _ := strings.Cut(out.String(), "\t")
	if size == "0" {
		return 0, nil
	}

	parsed, err := strconv.ParseFloat(size, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse du output")
	}

	return parsed, nil
}

var currentUID int = -1

// GetDiskUsageFromStatfs: Current disk usage of temp path
func GetDiskUsageFromStatfs(path string) (float64, float64, error) {
	// We need to compute the disk usage percentage for the temp path
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	if err != nil {
		return 0, 0, err
	}

	if currentUID == -1 {
		currentUID = os.Getuid()
	}

	var availableSpace uint64
	if currentUID == 0 {
		// Sudo  has mounted
		availableSpace = stat.Bfree * uint64(stat.Bsize)
	} else {
		// non Sudo has mounted
		availableSpace = stat.Bavail * uint64(stat.Bsize)
	}

	totalSpace := stat.Blocks * uint64(stat.Bsize)
	usedSpace := float64(totalSpace - availableSpace)
	return usedSpace, float64(usedSpace) / float64(totalSpace) * 100, nil
}

// GetAvailFree returns the bytes available to unprivileged users and the
// total free bytes, including those reserved for root, on the filesystem
// containing path.
func GetAvailFree(path string) (avail, free uint64, err error) {
	avail, free, _, err = GetAvailFreeTotal(path)
	if err != nil {
		return 0, 0, err
	}
	return avail, free, nil
}

func GetAvailFreeTotal(path string) (avail, free, total uint64, err error) {
	var stat unix.Statfs_t
	err = unix.Statfs(path, &stat)
	// unix.Statfs calls statfs, which states "unit is bsize" (not iosize/frsize)
	blocksToBytes := uint64(stat.Bsize)
	return stat.Bavail * blocksToBytes, stat.Bfree * blocksToBytes, stat.Blocks * blocksToBytes, err
}

// GetFileTimes returns the access and change times of a local file. The
// modification time is available portably from info.ModTime.
func GetFileTimes(info fs.FileInfo) (atime, ctime time.Time) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return info.ModTime(), info.ModTime()
	}
	return time.Unix(stat.Atim.Sec, stat.Atim.Nsec), time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec)
}

// IsProtectedSystemFile reports false: Linux has no system file attribute.
func IsProtectedSystemFile(info fs.FileInfo) bool {
	return false
}

// GetFreeRam: Available ram
func GetFreeRam() (uint64, error) {
	var sysinfo unix.Sysinfo_t
	err := unix.Sysinfo(&sysinfo)
	if err != nil {
		return 0, err
	}
	return sysinfo.Freeram * uint64(sysinfo.Unit), nil
}

// TotalMemoryBytes returns total physical RAM in bytes, or 0 on error.
func TotalMemoryBytes() uint64 {
	var sysinfo unix.Sysinfo_t
	if err := unix.Sysinfo(&sysinfo); err != nil {
		return 0
	}
	return uint64(sysinfo.Totalram) * uint64(sysinfo.Unit)
}

// List all mount points which were mounted using cloudfuse
func ListMountPoints() ([]string, error) {
	file, err := os.Open("/etc/mtab")
	if err != nil {
		return nil, err
	}

	defer file.Close()

	// Read /etc/mtab file line by line
	var mntList []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()

		// If there is any directory mounted using cloudfuse its of our interest
		if strings.HasPrefix(line, "cloudfuse") {
			// Extract the mount path from this line
			mntPath := strings.Split(line, " ")[1]
			mntList = append(mntList, mntPath)
		}
	}
	return mntList, nil
}
