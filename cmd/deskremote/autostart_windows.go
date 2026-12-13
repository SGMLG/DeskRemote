//go:build windows

package main

import (
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const runRegistryKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const appRegistryName = "DeskRemote"

func setAutostart(enable bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegistryKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if enable {
		exePath, err := os.Executable()
		if err != nil {
			return err
		}
		cmdLine := `"` + exePath + `"`
		for i := 1; i < len(os.Args); i++ {
			arg := os.Args[i]
			lower := strings.ToLower(arg)
			if strings.HasPrefix(lower, "-pin") || strings.HasPrefix(lower, "--pin") ||
				strings.HasPrefix(lower, "-token") || strings.HasPrefix(lower, "--token") ||
				strings.HasPrefix(lower, "-tg-token") || strings.HasPrefix(lower, "--tg-token") {
				if !strings.Contains(arg, "=") && i+1 < len(os.Args) && !strings.HasPrefix(os.Args[i+1], "-") {
					i++
				}
				continue
			}
			if strings.Contains(arg, " ") || strings.Contains(arg, `"`) {
				escapedArg := strings.ReplaceAll(arg, `"`, `\"`)
				cmdLine += ` "` + escapedArg + `"`
			} else {
				cmdLine += " " + arg
			}
		}
		return k.SetStringValue(appRegistryName, cmdLine)
	}
	return k.DeleteValue(appRegistryName)
}

func isAutostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegistryKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()

	_, _, err = k.GetStringValue(appRegistryName)
	return err == nil
}
