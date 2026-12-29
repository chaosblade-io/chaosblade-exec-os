/*
 * Copyright 2025 The ChaosBlade Authors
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

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/chaosblade-io/chaosblade-spec-go/channel"
	"github.com/chaosblade-io/chaosblade-spec-go/log"
	"github.com/chaosblade-io/chaosblade-spec-go/spec"
	"github.com/chaosblade-io/chaosblade-spec-go/util"

	"github.com/chaosblade-io/chaosblade-exec-os/exec/disk"
	"github.com/chaosblade-io/chaosblade-exec-os/exec/model"
)

var (
	executors        = model.GetAllOsExecutors()
	models           = model.GetAllExpModels()
	modelMap         = make(map[string]spec.ExpModelCommandSpec)
	modelActionFlags = make(map[string][]spec.ExpFlag)
)

func init() {
	for _, commandSpec := range models {
		modelMap[commandSpec.Name()] = commandSpec
		xes := make([]spec.ExpFlag, len(commandSpec.Flags()))
		for i, f := range commandSpec.Flags() {
			xes[i] = spec.ExpFlag{
				Name:    f.FlagName(),
				Default: f.FlagDefault(),
				Desc:    f.FlagDesc(),
			}
		}
		for _, modelAction := range commandSpec.Actions() {
			matchers := make([]spec.ExpFlag, len(modelAction.Matchers()))
			for i, f := range modelAction.Matchers() {
				matchers[i] = spec.ExpFlag{
					Name:    f.FlagName(),
					Default: f.FlagDefault(),
					Desc:    f.FlagDesc(),
				}
			}
			flags := make([]spec.ExpFlag, len(modelAction.Flags()))
			for i, f := range modelAction.Flags() {
				flags[i] = spec.ExpFlag{
					Name:    f.FlagName(),
					Default: f.FlagDefault(),
					Desc:    f.FlagDesc(),
				}
			}
			util.MergeModels()
			modelActionFlags[commandSpec.Name()+modelAction.Name()] = append(
				append(flags, append(xes, matchers...)...),
				model.UidFlag,
				model.ChannelFlag,
				model.NsTargetFlag,
				model.NsPidFlag,
				model.NsMntFlag,
				model.NsNetFlag,
				model.DebugFlag,
			)
		}
	}
}

func main() {
	args := os.Args
	if len(args) == 6 && args[1] == disk.MaintainMode {
		util.InitLog(util.Bin)
		disk.MaintainFill(context.Background(), args[2], args[3], args[4], args[5] == spec.True)
		return
	}
	if len(args) < 4 {
		exitAndPrint(spec.ReturnFail(spec.OsCmdExecFailed, fmt.Sprintf("invalid parameter, %v", args)), 0)
	} else {
		// example => create cpu load cpu-percent=60
		mode := args[1]
		target := args[2]
		action := args[3]

		// get expModel
		expModel := &spec.ExpModel{
			Target:     target,
			ActionName: action,
			ActionFlags: func() map[string]string {
				flagsx := modelActionFlags[target+action]

				flagsValues := make(map[string]*string, len(flagsx))

				cmd := flag.NewFlagSet(os.Args[0], flag.ExitOnError)

				for _, f := range flagsx {
					s := cmd.String(f.Name, f.Default, f.Desc)
					flagsValues[f.Name] = s
				}

				if err := cmd.Parse(os.Args[4:]); err != nil {
					exitAndPrint(spec.ReturnFail(spec.OsCmdExecFailed, fmt.Sprintf("invalid parameter, %v", err)), 0)
				}

				actionFlags := make(map[string]string, len(flagsx))
				for k, v := range flagsValues {
					actionFlags[k] = *v
				}
				return actionFlags
			}(),
		}

		ctx := context.Background()
		if mode != spec.Create && mode != spec.Destroy {
			exitAndPrint(spec.ReturnFail(spec.OsCmdExecFailed, fmt.Sprintf("invalid parameter, %v", args)), 0)
		}

		uid := expModel.ActionFlags[model.UidFlag.Name]

		ctx = context.WithValue(ctx, spec.Uid, uid)
		if mode == spec.Destroy {
			ctx = spec.SetDestroyFlag(ctx, uid)
		} else {
			if uid == "" {
				uid, _ = util.GenerateUid()
			}
		}

		if expModel.ActionFlags[model.DebugFlag.Name] == spec.True {
			util.Debug = true
		}
		util.InitLog(util.Bin)
		log.Infof(ctx, "mode: %s, target: %s, action: %s, flags %v", mode, target, action, expModel.ActionFlags)

		key := expModel.Target + expModel.ActionName
		executor := executors[key]
		if executor == nil {
			exitAndPrint(spec.ReturnFail(spec.OsCmdExecFailed, fmt.Sprintf("not found executor, target: %s, action: %s", target, action)), 0)
		} else {
			if expModel.ActionFlags[model.ChannelFlag.Name] == spec.LocalChannel {
				executor.SetChannel(channel.NewLocalChannel())
			} else if expModel.ActionFlags[model.ChannelFlag.Name] == spec.NSExecBin {

				ctx = context.WithValue(ctx, model.NsTargetFlag.Name, expModel.ActionFlags[model.NsTargetFlag.Name])

				if expModel.ActionFlags[model.NsPidFlag.Name] == spec.True {
					ctx = context.WithValue(ctx, model.NsPidFlag.Name, spec.True)
				}
				if expModel.ActionFlags[model.NsMntFlag.Name] == spec.True {
					ctx = context.WithValue(ctx, model.NsMntFlag.Name, spec.True)
				}
				if expModel.ActionFlags[model.NsNetFlag.Name] == spec.True {
					ctx = context.WithValue(ctx, model.NsNetFlag.Name, spec.True)
				}

				nsChannel := channel.NewNSExecChannel()
				if _, ok := executor.(*disk.FillActionExecutor); ok {
					exitAndPrint(runDiskFillInNamespace(ctx, mode, expModel.ActionFlags, nsChannel), 0)
				}
				executor.SetChannel(nsChannel)
			} else {
				executor.SetChannel(channel.NewLocalChannel())
			}
			exitAndPrint(executor.Exec(uid, ctx, expModel), 0)
		}
	}
}

// 让文件创建、容量读取、维护和销毁都在同一个目标命名空间执行。
func runDiskFillInNamespace(ctx context.Context, mode string, flags map[string]string, cl spec.Channel) *spec.Response {
	self, err := os.Executable()
	if err != nil {
		return spec.ReturnFail(spec.OsCmdExecFailed, err.Error())
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	args := []string{quote(mode), "disk", "fill", "--channel=local"}
	for _, name := range []string{"uid", "path", "size", "percent", "reserve", "retain-handle", "debug"} {
		if value := flags[name]; value != "" {
			args = append(args, quote("--"+name+"="+value))
		}
	}
	return cl.Run(ctx, quote(self), strings.Join(args, " "))
}

func exitAndPrint(response *spec.Response, code int) {
	fmt.Println(response.Print())
	os.Exit(code)
}
