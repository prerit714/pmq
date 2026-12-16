// Shells a command can run in, and how each one is invoked.
package main

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"runtime"
	"unicode/utf16"
)

const (
	shellSh         = "sh"
	shellBash       = "bash"
	shellPowerShell = "powershell" // Windows PowerShell 5.1
	shellPwsh       = "pwsh"       // PowerShell 7+
	shellCmd        = "cmd"
)

// defaultShell is the shell used when neither the request nor -shell names one.
func defaultShell() string {
	if runtime.GOOS == "windows" {
		return shellPowerShell
	}
	return shellSh
}

func validShell(s string) bool {
	switch s {
	case shellSh, shellBash, shellPowerShell, shellPwsh, shellCmd:
		return true
	}
	return false
}

// shellArgv returns the program and arguments that run cmdline in shell.
func shellArgv(shell, cmdline string) ([]string, error) {
	switch shell {
	case shellSh, shellBash:
		return []string{shell, "-c", cmdline}, nil
	case shellPowerShell, shellPwsh:
		return []string{shell, "-NoProfile", "-NonInteractive", "-Command", powerShellWrapper(cmdline)}, nil
	case shellCmd:
		if runtime.GOOS != "windows" {
			return nil, fmt.Errorf("shell %q is only available on Windows", shell)
		}
		// proc_windows.go replaces the command line: cmd has its own quoting.
		return []string{"cmd", "/d", "/s", "/c", cmdline}, nil
	}
	return nil, fmt.Errorf("unknown shell %q (want sh, bash, powershell, pwsh or cmd)", shell)
}

// psExit is appended to the user's script. It turns the outcome of the last
// statement into the exit code: 0 if it succeeded, else the exit code of the
// last native program, else 1. An explicit `exit N` in the script never
// reaches it.
const psExit = "\nexit $(if($?){0}elseif($LASTEXITCODE){$LASTEXITCODE}else{1})"

// powerShellWrapper returns a -Command argument that runs cmdline.
//
//   - The script travels as base64 UTF-16, so the argument holds no character
//     that any command-line parser treats specially.
//   - -Command, not -EncodedCommand: with the latter PowerShell 5.1 writes
//     errors and progress records as CLIXML when stderr is not a console.
//   - Progress records are switched off and output is UTF-8; the default is
//     the console code page, which mangles non-ASCII text.
func powerShellWrapper(cmdline string) string {
	units := utf16.Encode([]rune(cmdline + psExit))
	raw := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(raw[2*i:], u)
	}
	return "$ProgressPreference='SilentlyContinue';" +
		"try{[Console]::OutputEncoding=New-Object Text.UTF8Encoding $false;$OutputEncoding=[Console]::OutputEncoding}catch{};" +
		". ([scriptblock]::Create([Text.Encoding]::Unicode.GetString([Convert]::FromBase64String('" +
		base64.StdEncoding.EncodeToString(raw) + "'))))"
}
