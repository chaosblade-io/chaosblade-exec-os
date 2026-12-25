/*
 * Copyright 1999-2020 Alibaba Group Holding Ltd.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package disk

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	osExec "os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/chaosblade-io/chaosblade-exec-os/exec/category"
	"github.com/chaosblade-io/chaosblade-spec-go/log"
	"github.com/chaosblade-io/chaosblade-spec-go/spec"
	"github.com/chaosblade-io/chaosblade-spec-go/util"
)

const FillDiskBin = "chaos_filldisk"

type FillActionSpec struct {
	spec.BaseExpActionCommandSpec
}

func NewFillActionSpec() spec.ExpActionCommandSpec {
	return &FillActionSpec{
		spec.BaseExpActionCommandSpec{
			ActionMatchers: []spec.ExpFlagSpec{
				&spec.ExpFlag{
					Name: "path",
					Desc: "The path of directory where the disk is populated, default value is /",
				},
			},
			ActionFlags: []spec.ExpFlagSpec{
				&spec.ExpFlag{
					Name: "size",
					Desc: "Disk fill size, unit is MB. The value is a positive integer without unit, for example, --size 1024",
				},
				&spec.ExpFlag{
					Name: "percent",
					Desc: "Total percentage of disk occupied by the specified path. If size and the flag exist, use this flag first. The value must be positive integer without %",
				},
				&spec.ExpFlag{
					Name: "reserve",
					Desc: "Disk reserve size, unit is MB. The value is a positive integer without unit. If size, percent and reserve flags exist, the priority is as follows: percent > reserve > size",
				},
				&spec.ExpFlag{
					Name:   "retain-handle",
					Desc:   "Whether to retain the big file handle, default value is false.",
					NoArgs: true,
				},
			},
			ActionExecutor: &FillActionExecutor{},
			ActionExample: `
# Perform a disk fill of 40G to achieve a full disk (34G available)
blade create disk fill --path /home --size 40000

# Performs populating the disk by percentage, and retains the file handle that populates the disk
Command: "blade c disk fill --path /home --percent 80 --retain-handle

# Perform a fixed-size experimental scenario
blade c disk fill --path /home --reserve 1024`,
			ActionPrograms:   []string{FillDiskBin},
			ActionCategories: []string{category.SystemDisk},
		},
	}
}

func (*FillActionSpec) Name() string {
	return "fill"
}

func (*FillActionSpec) Aliases() []string {
	return []string{}
}

func (*FillActionSpec) ShortDesc() string {
	return "Fill the specified directory path"
}

func (f *FillActionSpec) LongDesc() string {
	if f.ActionLongDesc != "" {
		return f.ActionLongDesc
	}
	return "Fill the specified directory path. If the path is not directory or does not exist, an error message will be returned."
}

type FillActionExecutor struct{}

func (*FillActionExecutor) Name() string {
	return "fill"
}

func (fae *FillActionExecutor) Exec(uid string, ctx context.Context, model *spec.ExpModel) *spec.Response {
	directory := "/"
	path := model.ActionFlags["path"]
	if path != "" {
		directory = path
	}
	if !util.IsDir(directory) {
		log.Errorf(ctx, "`%s`: path is illegal, is not a directory", directory)
		return spec.ResponseFailWithFlags(spec.ParameterIllegal, "path", directory, "it must be a directory")
	}
	// Direct chaos_os callers without --uid retain the original path-based API.
	// An explicit UID (passed by blade) owns a separate file even in the same directory.
	if supplied, ok := ctx.Value(spec.Uid).(string); ok {
		uid = supplied
	}
	if _, ok := spec.IsDestroy(ctx); ok {
		return stopFill(directory, uid)
	} else {
		retainHandle := model.ActionFlags["retain-handle"] == "true"
		percent := model.ActionFlags["percent"]
		if percent == "" {
			reserve := model.ActionFlags["reserve"]
			if reserve == "" {
				size := model.ActionFlags["size"]
				if size == "" {
					return spec.ResponseFailWithFlags(spec.ParameterLess, "size|percent")
				}
				_, err := strconv.Atoi(size)
				if err != nil {
					log.Errorf(ctx, "`%s`: size is illegal, it must be positive integer", size)
					return spec.ResponseFailWithFlags(spec.ParameterIllegal, "size", size, "it must be positive integer")
				}
				return startFill(ctx, uid, directory, size, percent, reserve, retainHandle)
			}
			_, err := strconv.Atoi(reserve)
			if err != nil {
				log.Errorf(ctx, "`%s`: reserve is illegal, it must be positive integer", reserve)
				return spec.ResponseFailWithFlags(spec.ParameterIllegal, "reserve", reserve, "it must be positive integer")
			}
			return startFill(ctx, uid, directory, "", percent, reserve, retainHandle)
		}
		_, err := strconv.Atoi(percent)
		if err != nil {
			log.Errorf(ctx, "`%s`: percent is illegal, it must be positive integer", percent)
			return spec.ResponseFailWithFlags(spec.ParameterIllegal, "percent", percent, "it must be positive integer")
		}
		return startFill(ctx, uid, directory, "", percent, "", retainHandle)
	}
}

func (*FillActionExecutor) SetChannel(_ spec.Channel) {}

const (
	fillDataFile         = "chaos_filldisk.log.dat"
	fillMaintainInterval = 2 * time.Second
	fillMiB              = 1024 * 1024
	fillWorkerFD         = 3
	MaintainMode         = "maintain-disk-fill"
)

func fillFilePath(directory, uid string) string {
	name := fillDataFile
	if uid != "" {
		name += fmt.Sprintf(".%x", sha256.Sum256([]byte(uid)))
	}
	return filepath.Join(directory, name)
}

func startFill(ctx context.Context, uid, directory, size, percent, reserve string, retainHandle bool) *spec.Response {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	size, err = calculateFileSize(ctx, directory, size, percent, reserve)
	if err != nil {
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	mb, err := strconv.ParseInt(size, 10, 64)
	if err != nil || mb < 0 || mb > math.MaxInt64/fillMiB {
		return spec.ResponseFailWithFlags(spec.ParameterInvalid, "size", size, "invalid fill size")
	}
	name := fillFilePath(directory, uid)
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	defer file.Close()

	pending := mb * fillMiB
	if pending == 0 || preallocateFill(ctx, file, 0, pending) {
		pending = 0
	}
	if pending == 0 && percent == "" && !retainHandle {
		return spec.Success()
	}
	if err := startFillWorker(file, name, percent, pending, retainHandle); err != nil {
		if fillFileIsCurrent(file, name) {
			_ = os.Remove(name)
		}
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	return spec.Success()
}

var getSysStatFunc = func(directory string) *syscall.Statfs_t {
	var stat syscall.Statfs_t
	syscall.Statfs(directory, &stat)
	return &stat
}

// calculateFileSize returns the size which should be filled, unit is M
func calculateFileSize(ctx context.Context, directory, size, percent, reserve string) (string, error) {
	if percent == "" && reserve == "" {
		return size, nil
	}
	stat := getSysStatFunc(directory)
	freeBytes := stat.Bfree * uint64(stat.Bsize)

	if percent != "" {
		p, err := strconv.Atoi(percent)
		if err != nil {
			return "", err
		}
		deficit, err := fillDeficitBytes(stat, p)
		if err != nil {
			return "", err
		}
		log.Debugf(ctx, "fill deficit bytes: %d", deficit)
		return fmt.Sprintf("%.f", math.Floor(float64(deficit)/(1024.0*1024.0))), nil
	} else {
		r, err := strconv.ParseFloat(reserve, 64)
		if err != nil {
			return "", err
		}
		availableMB := float64(freeBytes) / (1024.0 * 1024.0)
		if availableMB <= r {
			return "", fmt.Errorf("the disk has available size %.2f, less than expected", availableMB)
		}
		expectSize := math.Floor(availableMB - r)
		return fmt.Sprintf("%.f", expectSize), nil
	}
}

// Removing the owned file revokes the worker's lease without searching for or killing processes.
func stopFill(directory, uid string) *spec.Response {
	err := os.Remove(fillFilePath(directory, uid))
	if err == nil {
		return spec.Success()
	}
	if !errors.Is(err, os.ErrNotExist) {
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	if uid != "" {
		legacy := fillFilePath(directory, "")
		if _, err := os.Lstat(legacy); err == nil {
			return spec.ReturnFail(spec.OsCmdExecFailed, fmt.Sprintf("cannot determine the owner of disk fill file %q; stop the experiment with the version that started it", legacy))
		} else if !errors.Is(err, os.ErrNotExist) {
			return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
		}
	}
	return spec.Success()
}

func fillFileIsCurrent(file *os.File, name string) bool {
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return false
	}
	current, err := os.Lstat(name)
	return err == nil && os.SameFile(opened, current)
}

func preallocateFill(ctx context.Context, file *os.File, offset, length int64) bool {
	args := []string{"-o", strconv.FormatInt(offset, 10), "-l", strconv.FormatInt(length, 10), "/proc/self/fd/3"}
	cmd := osExec.CommandContext(ctx, "fallocate", args...)
	cmd.ExtraFiles = []*os.File{file}
	return cmd.Run() == nil
}

func writeFill(file *os.File, name string, offset, length int64) error {
	buf := make([]byte, fillMiB)
	for length > 0 && fillFileIsCurrent(file, name) {
		n := int64(len(buf))
		if length < n {
			n = length
		}
		written, err := file.WriteAt(buf[:n], offset)
		if err != nil {
			return err
		}
		offset += int64(written)
		length -= int64(written)
	}
	return nil
}

// fillDeficitBytes returns the bytes needed to bring true disk usage up to percent.
// It uses Bfree (all free blocks, including root-reserved) so reserved space is not
// miscounted as used, and works in bytes to avoid percentage-rounding headroom.
func fillDeficitBytes(stat *syscall.Statfs_t, percent int) (int64, error) {
	total := int64(stat.Blocks) * int64(stat.Bsize)
	free := int64(stat.Bfree) * int64(stat.Bsize)
	used := total - free
	target := total * int64(percent) / 100
	deficit := target - used
	if deficit <= 0 {
		return 0, fmt.Errorf("the disk has been used >= %d%%, no fill needed", percent)
	}
	if deficit > free {
		deficit = free
	}
	return deficit, nil
}

func startFillWorker(file *os.File, name, percent string, pending int64, retain bool) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := osExec.Command(self, MaintainMode, name, percent, strconv.FormatInt(pending, 10), strconv.FormatBool(retain))
	cmd.ExtraFiles = []*os.File{file}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

// MaintainFill uses the descriptor inherited from create. It never reopens a pathname,
// so an old worker cannot write to a replacement file even if the UID is reused.
func MaintainFill(ctx context.Context, name, percent, pending string, retain bool) {
	file := os.NewFile(fillWorkerFD, name)
	defer file.Close()
	initial, err := strconv.ParseInt(pending, 10, 64)
	if err != nil || initial < 0 || !fillFileIsCurrent(file, name) {
		return
	}
	if initial > 0 {
		if err := writeFill(file, name, 0, initial); err != nil && !errors.Is(err, syscall.ENOSPC) {
			log.Warnf(ctx, "initial disk fill failed: %v", err)
			return
		}
	}
	p, _ := strconv.Atoi(percent)
	for (p > 0 || retain) && fillFileIsCurrent(file, name) {
		var stat syscall.Statfs_t
		if p > 0 && syscall.Fstatfs(int(file.Fd()), &stat) == nil {
			if deficit, err := fillDeficitBytes(&stat, p); err == nil && deficit >= fillMiB {
				info, err := file.Stat()
				if err != nil {
					return
				}
				if !preallocateFill(ctx, file, info.Size(), deficit) {
					if err := writeFill(file, name, info.Size(), deficit); err != nil && !errors.Is(err, syscall.ENOSPC) {
						log.Warnf(ctx, "disk fill top-up failed: %v", err)
					}
				}
			}
		}
		time.Sleep(fillMaintainInterval)
	}
}
