package runner

// Windows Server 2022 and later over SSH. The runner logs in to the OpenSSH server of
// the machine, whose shell is cmd.exe, and runs each step as one powershell.exe command
// with an encoded script, so that a command line stays under the 8191 characters cmd.exe
// accepts. Every script prints one line of JSON, with every character outside ASCII
// escaped, which the runner decodes.
//
// The facts read the identity of the machine from Windows itself: the product and build
// from the registry, the firmware UUID, serial and machine GUID. The build the machine
// reports names the release, whatever version the inventory declares. The updates Windows
// Update offers are stored as a findings file beside the facts.
//
// A patch searches Windows Update, chooses the updates of the classifications of the
// policy and installs them. Windows Update refuses to download or install in a remote
// session, so the install runs as a scheduled task of SYSTEM that the runner registers,
// starts, waits for and removes; the task reads its script from a registry key that stays
// on the machine. Only the update history counts an update as installed: a row of the
// install, newer than the history read before it, with a result of success and an install
// date. A patch reboots for as long as the machine asks for one, up to winMaxReboots
// times, and searches again, up to winMaxRounds rounds, since an update can offer the
// next one only once it is installed.

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

const (
	// WindowsFamily is the operating-system family of a Windows Server.
	WindowsFamily = "windows"
	// FileWindowsFindings is the findings file the facts of a Windows Server store: one
	// row per update Windows Update offers the machine.
	FileWindowsFindings = "vulnerability-findings.json"

	winMinSSHBuild   = 20348 // Windows Server 2022, the first release served over SSH
	winBuild2019     = 17763 // Windows Server 2019, served by the remote-management path
	winMinWinRMBuild = 14393 // Windows Server 2016, the first release served over HTTPS remote management
	winMaxRounds     = 3     // searches and installs of one patch
	winMaxReboots    = 3     // reboots of one patch
	winMaxCommand    = 8191  // the longest command line cmd.exe accepts
	winHistoryMax    = 1000  // the newest rows of the update history read

	winTask        = "OpenOva-MachineRunner-Patch"
	winKey         = `HKLM:\SOFTWARE\OpenOva\MachineRunner`
	winPowerShell  = "powershell.exe -NoProfile -NonInteractive -InputFormat None -ExecutionPolicy Bypass -OutputFormat Text -EncodedCommand "
	winReboot      = "shutdown.exe /r /t 5 /f /d p:2:17"
	winSearchQuery = "IsInstalled=0 and IsHidden=0" // drivers too: the class all takes them

	// The update classifications of Windows Update.
	winCatSecurity = "0fa1201d-4330-4fa8-8ae9-b877473b6441"
	winCatCritical = "e6cf1350-c01b-414d-a61f-263d14d133b4"
	winCatUpdates  = "cd5ffd1e-e932-4e3a-bf74-18bf0b1bbd83"
	winCatRollups  = "28bc880e-0592-4cbf-8f95-c79b17911d5f"
	winCatUpgrades = "3689bdc8-b205-4af4-8d4a-a63924c5e9d5"
)

// winReleases names the Windows Server release of each first build.
var winReleases = map[int]string{14393: "2016", 17763: "2019", 20348: "2022", 26100: "2025"}

// winPrelude starts every script: errors stop it, and A prints one object as JSON on one
// line. Without the type data of System.Array, PowerShell 5.1 prints an array as an array
// and not as an object with a value and a count.
const winPrelude = `$ErrorActionPreference='Stop';$ProgressPreference='SilentlyContinue'
try{Remove-TypeData System.Array}catch{}
function A($o){[regex]::Replace((ConvertTo-Json -InputObject $o -Compress -Depth 5),'[^\x00-\x7e]',{param($m)'\u{0:x4}' -f [int][char]$m.Value})}`

// winIdentityScript reads the release, build, firmware identity and boot of the machine.
const winIdentityScript = `$o=Get-CimInstance Win32_OperatingSystem;$p=Get-CimInstance Win32_ComputerSystemProduct;$b=Get-CimInstance Win32_BIOS
$v=Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
$g=(Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Cryptography').MachineGuid
$i='';try{$i=[string](Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Memory Management\PrefetchParameters' -Name BootId).BootId}catch{}
A @{product=[string]$v.ProductName;installationType=[string]$v.InstallationType;build=[string]$v.CurrentBuildNumber;ubr=[string]$v.UBR;major=[string]$v.CurrentMajorVersionNumber;minor=[string]$v.CurrentMinorVersionNumber;displayVersion=[string]$v.DisplayVersion;uuid=[string]$p.UUID;serial=[string]$b.SerialNumber;machineGuid=[string]$g;arch=[string]$env:PROCESSOR_ARCHITECTURE;bootId=$i;lastBoot=$o.LastBootUpTime.ToUniversalTime().ToString('o')}`

// winSearchScript lists the updates Windows Update offers and does not hide.
const winSearchScript = `$s=New-Object -ComObject Microsoft.Update.Session;$s.ClientApplicationID='openova-machine-runner';$r=$s.CreateUpdateSearcher().Search("` + winSearchQuery + `")
$u=@(foreach($x in $r.Updates){@{id=[string]$x.Identity.UpdateID;title=[string]$x.Title;severity=[string]$x.MsrcSeverity;kb=@(foreach($k in $x.KBArticleIDs){[string]$k});categories=@(foreach($c in $x.Categories){[string]$c.CategoryID});published=$x.LastDeploymentChangeTime.ToUniversalTime().ToString('o')}})
A @{result=[int]$r.ResultCode;updates=$u}`

// winHistoryScript reads the newest rows of the update history.
var winHistoryScript = `$h=(New-Object -ComObject Microsoft.Update.Session).CreateUpdateSearcher();$n=$h.GetTotalHistoryCount();$e=@()
if($n -gt 0){$e=@(foreach($x in $h.QueryHistory(0,[Math]::Min($n,` + strconv.Itoa(winHistoryMax) + `))){$d='';if($x.Date -is [datetime]){$d=$x.Date.ToUniversalTime().ToString('o')};@{id=[string]$x.UpdateIdentity.UpdateID;rev=[int]$x.UpdateIdentity.RevisionNumber;title=[string]$x.Title;operation=[int]$x.Operation;result=[int]$x.ResultCode;date=$d}})}
A @{count=$n;entries=$e}`

// winRebootScript asks Windows Update and the servicing stack whether a reboot is pending.
const winRebootScript = `$w=(New-Object -ComObject Microsoft.Update.SystemInfo).RebootRequired
$c=Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending'
$a=Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired'
A @{wu=[bool]$w;cbs=[bool]$c;au=[bool]$a}`

// winWorker is the script of the scheduled task: it installs the updates whose ids the
// registry key names and writes its result there.
const winWorker = `$ErrorActionPreference='Stop';$k='` + winKey + `'
try{$ids=@(((Get-ItemProperty $k -Name Ids).Ids -split ',')|Where-Object{$_})
$s=New-Object -ComObject Microsoft.Update.Session;$s.ClientApplicationID='openova-machine-runner';$r=$s.CreateUpdateSearcher().Search("` + winSearchQuery + `")
$c=New-Object -ComObject Microsoft.Update.UpdateColl
foreach($x in $r.Updates){if($ids -contains $x.Identity.UpdateID){if(-not $x.EulaAccepted){$x.AcceptEula()};[void]$c.Add($x)}}
$v='done 0 0'
if($c.Count -gt 0){$d=$s.CreateUpdateDownloader();$d.Updates=$c;[void]$d.Download();$i=$s.CreateUpdateInstaller();$i.Updates=$c;$z=$i.Install();$v='done '+[int]$z.ResultCode+' '+$c.Count}
}catch{$v='error: '+($_.Exception.Message -replace '[^\x20-\x7e]',' ')}
Set-ItemProperty -Path $k -Name Result -Value $v`

// winPrepareScript writes the script of the scheduled task into the registry key.
var winPrepareScript = "if(-not(Test-Path " + psQuote(winKey) + ")){New-Item -Path " + psQuote(winKey) + " -Force|Out-Null}\n" +
	"Set-ItemProperty -Path " + psQuote(winKey) + " -Name Worker -Value " + psQuote(winWorker) + "\n'prepared'"

// winInstallTemplate registers the scheduled task, starts it and waits for its result
// for up to the apply budget and thirty seconds, which ends before the runner stops
// waiting. The task itself stops at the apply budget.
const winInstallTemplate = `$k='@KEY@';$t='@TASK@'
Set-ItemProperty -Path $k -Name Ids -Value '@IDS@'
Remove-ItemProperty -Path $k -Name Result -ErrorAction SilentlyContinue
$a=New-ScheduledTaskAction -Execute 'powershell.exe' -Argument '-NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand @RUN@'
$p=New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
$s=New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Minutes @MIN@)
Register-ScheduledTask -TaskName $t -Action $a -Principal $p -Settings $s -Force|Out-Null
$v='timeout'
try{Start-ScheduledTask -TaskName $t
$w=0;while($w -lt @WAIT@){Start-Sleep -Seconds 10;$w+=10
$x=(Get-ItemProperty -Path $k -Name Result -ErrorAction SilentlyContinue).Result
if($x){$v=$x;break}
if($w -ge 30 -and (Get-ScheduledTask -TaskName $t).State -eq 'Ready'){$x=(Get-ItemProperty -Path $k -Name Result -ErrorAction SilentlyContinue).Result;if($x){$v=$x}else{$v='error: the task '+$t+' ended without a result'};break}}
}finally{Unregister-ScheduledTask -TaskName $t -Confirm:$false}
A $v`

// winInstallFill fills the template of the install but for the ids of the updates.
var winInstallFill = strings.NewReplacer(
	"@KEY@", winKey,
	"@TASK@", winTask,
	"@RUN@", winEncode("$ErrorActionPreference='Stop';iex (Get-ItemProperty "+psQuote(winKey)+" -Name Worker).Worker"),
	"@MIN@", strconv.FormatInt(int64(applyBudget/time.Minute), 10),
	"@WAIT@", strconv.FormatInt(int64(applyBudget/time.Second)+30, 10),
)

// winDoneRE is the result the task writes when the install ended: the result code of
// Windows Update's install and the number of updates the task gave it.
var winDoneRE = regexp.MustCompile(`^done ([0-9]+) ([0-9]+)$`)

// winResultNames names the result codes of a Windows Update install.
var winResultNames = map[int]string{0: "not started", 1: "in progress", 2: "succeeded", 3: "succeeded with errors",
	4: "failed", 5: "aborted"}

// winResult says a result code of a Windows Update install in words.
func winResult(code int) string {
	if name, ok := winResultNames[code]; ok {
		return fmt.Sprintf("the result %d (%s)", code, name)
	}
	return fmt.Sprintf("the unknown result %d", code)
}

// winFailed names the updates that failed to install, sorted by title.
func winFailed(failedIDs map[string]string) string {
	titles := make([]string, 0, len(failedIDs))
	for _, title := range failedIDs {
		titles = append(titles, title)
	}
	sort.Strings(titles)
	return fmt.Sprintf("%d updates failed to install: %s", len(titles), strings.Join(titles, "; "))
}

// psQuote quotes s as a PowerShell string that expands nothing.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// winEncode encodes a script for -EncodedCommand: UTF-16LE in base64.
func winEncode(script string) string {
	units := utf16.Encode([]rune(script))
	b := make([]byte, 0, 2*len(units))
	for _, u := range units {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// winCommand is the command line that runs a script after the prelude.
func winCommand(script string) string { return winPowerShell + winEncode(winPrelude+"\n"+script) }

// winInstallScript is the install of the updates of the ids, joined by commas.
func winInstallScript(ids string) string {
	return strings.ReplaceAll(winInstallFill.Replace(winInstallTemplate), "@IDS@", ids)
}

// winSlice decodes a JSON array, a single value or null: PowerShell may print an array
// of one element as the element itself.
type winSlice[T any] []T

func (s *winSlice[T]) UnmarshalJSON(b []byte) error {
	switch {
	case string(b) == "null":
		*s = nil
		return nil
	case len(b) > 0 && b[0] == '[':
		var all []T
		if err := json.Unmarshal(b, &all); err != nil {
			return err
		}
		*s = all
		return nil
	}
	var one T
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*s = winSlice[T]{one}
	return nil
}

// winIdentity is what winIdentityScript prints.
type winIdentity struct {
	Product          string `json:"product"`
	InstallationType string `json:"installationType"`
	Build            string `json:"build"`
	UBR              string `json:"ubr"`
	Major            string `json:"major"`
	Minor            string `json:"minor"`
	DisplayVersion   string `json:"displayVersion"`
	UUID             string `json:"uuid"`
	Serial           string `json:"serial"`
	MachineGUID      string `json:"machineGuid"`
	Arch             string `json:"arch"`
	BootID           string `json:"bootId"`
	LastBoot         string `json:"lastBoot"`
}

// winUpdate is one update Windows Update offers.
type winUpdate struct {
	ID         string           `json:"id"`
	Title      string           `json:"title"`
	Severity   string           `json:"severity"`
	KB         winSlice[string] `json:"kb"`
	Categories winSlice[string] `json:"categories"`
	Published  string           `json:"published"`
}

// winSearch is what winSearchScript prints; Result 2 is a search that succeeded.
type winSearch struct {
	Result  int                 `json:"result"`
	Updates winSlice[winUpdate] `json:"updates"`
}

// winHistoryEntry is one row of the update history. Operation 1 is an install; Result 2
// is a success, 3 a success with errors, 4 a failure and 5 an abort.
type winHistoryEntry struct {
	ID        string `json:"id"`
	Rev       int    `json:"rev"`
	Title     string `json:"title"`
	Operation int    `json:"operation"`
	Result    int    `json:"result"`
	Date      string `json:"date"`
}

func (e winHistoryEntry) key() string {
	return strings.ToLower(e.ID) + "|" + strconv.Itoa(e.Rev) + "|" + strconv.Itoa(e.Operation) + "|" +
		strconv.Itoa(e.Result) + "|" + e.Date + "|" + e.Title
}

// winHistory is what winHistoryScript prints.
type winHistory struct {
	Count   int                       `json:"count"`
	Entries winSlice[winHistoryEntry] `json:"entries"`
}

// winRebootCheck is what winRebootScript prints.
type winRebootCheck struct {
	WU  bool `json:"wu"`
	CBS bool `json:"cbs"`
	AU  bool `json:"au"`
}

// readWinIdentity reads the identity of the machine of the session.
func readWinIdentity(ctx context.Context, c clock, s *scanSession) (winIdentity, error) {
	cctx, cancel := within(ctx, c, scanBudget)
	defer cancel()
	out := &limitBuffer{max: maxOutput}
	code, stderr, err := s.run(cctx, winCommand(winIdentityScript), nil, out)
	var id winIdentity
	switch {
	case err != nil:
		return id, err
	case out.over:
		return id, fmt.Errorf("the identity is larger than %d KiB", maxOutput>>10)
	case code != 0:
		return id, fmt.Errorf("the read of the identity exited %d: %s", code, lastLine(stderr))
	}
	if err := json.Unmarshal([]byte(lastLine(out.b.String())), &id); err != nil {
		return id, fmt.Errorf("the identity is not JSON: %w", err)
	}
	return id, nil
}

// fingerprint is the fingerprint of the identity, in the case readFacts gives on Linux.
func (id winIdentity) fingerprint() runresult.Fingerprint {
	return runresult.Fingerprint{
		FirmwareUUID: strings.ToLower(strings.TrimSpace(id.UUID)),
		Serial:       strings.TrimSpace(id.Serial),
		MachineID:    strings.ToLower(strings.TrimSpace(id.MachineGUID)),
	}
}

// server is the operating system of a Windows Server 2022 or later. The release is the
// one of the highest first build at or below the build the machine reports.
func (id winIdentity) server() (runresult.OS, error) {
	build, err := id.serverBuild()
	switch {
	case err != nil:
		return runresult.OS{}, err
	case build == winBuild2019:
		return runresult.OS{}, fmt.Errorf("the machine runs Windows Server 2019 (build %d), which is served by the remote-management path, not SSH", build)
	case build < winMinSSHBuild:
		return runresult.OS{}, fmt.Errorf("the machine runs a Windows Server older than 2022 (build %d)", build)
	}
	return id.release(build), nil
}

// older is the operating system of a Windows Server 2016 or 2019, the releases served
// over HTTPS remote management; 2022 and later are served by the SSH certificate path.
func (id winIdentity) older() (runresult.OS, error) {
	build, err := id.serverBuild()
	switch {
	case err != nil:
		return runresult.OS{}, err
	case build >= winMinSSHBuild:
		return runresult.OS{}, fmt.Errorf("the machine runs Windows Server 2022 or later (build %d), which is served by the SSH certificate path, not HTTPS remote management", build)
	case build < winMinWinRMBuild:
		return runresult.OS{}, fmt.Errorf("the machine runs a Windows Server older than 2016 (build %d)", build)
	}
	return id.release(build), nil
}

// forMode is the operating system of the machine as the mode of the run serves it.
func (id winIdentity) forMode(mode string) (runresult.OS, error) {
	if mode == ModeWinRM {
		return id.older()
	}
	return id.server()
}

// serverBuild is the build number of a Windows Server.
func (id winIdentity) serverBuild() (int, error) {
	if id.InstallationType != "Server" && id.InstallationType != "Server Core" {
		return 0, fmt.Errorf("the machine is not a Windows Server: installation type %q, product %q",
			id.InstallationType, id.Product)
	}
	build, err := strconv.Atoi(id.Build)
	if err != nil || build <= 0 {
		return 0, fmt.Errorf("the build number %q of the machine is not a number", id.Build)
	}
	return build, nil
}

// release is the operating system of a Windows Server of the build.
func (id winIdentity) release(build int) runresult.OS {
	first := 0
	for b := range winReleases {
		if b <= build && b > first {
			first = b
		}
	}
	arch := strings.ToLower(strings.TrimSpace(id.Arch))
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	var parts []string
	for _, p := range []string{id.Major, id.Minor, id.Build, id.UBR} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return runresult.OS{Family: WindowsFamily, Version: winReleases[first], Arch: arch, Kernel: strings.Join(parts, ".")}
}

// winSelect keeps the updates of the classifications: security takes the security
// updates and every update with a severity, bugfix the critical updates, the updates and
// the update rollups, all every update. A feature upgrade is never taken.
func winSelect(classes []string, updates []winUpdate) []winUpdate {
	var chosen []winUpdate
	for _, u := range updates {
		cats := map[string]bool{}
		for _, c := range u.Categories {
			cats[strings.ToLower(c)] = true
		}
		if !cats[winCatUpgrades] && winWanted(classes, u, cats) {
			chosen = append(chosen, u)
		}
	}
	return chosen
}

func winWanted(classes []string, u winUpdate, cats map[string]bool) bool {
	for _, c := range classes {
		switch {
		case c == ClassAll:
			return true
		case c == ClassSecurity && (cats[winCatSecurity] || u.Severity != ""):
			return true
		case c == ClassBugfix && (cats[winCatCritical] || cats[winCatUpdates] || cats[winCatRollups]):
			return true
		}
	}
	return false
}

// winBatches splits the updates into installs whose command line cmd.exe accepts. A
// servicing stack update is installed first and alone: the updates after it may need it.
// An update whose id is not a GUID is refused, since the id is written into the script.
func winBatches(updates []winUpdate) ([][]winUpdate, error) {
	var batches [][]winUpdate
	var rest []winUpdate
	for _, u := range updates {
		if !uuidRE.MatchString(u.ID) {
			return nil, fmt.Errorf("the update %q has an id that is not a GUID: %q", u.Title, u.ID)
		}
		if strings.Contains(strings.ToLower(u.Title), "servicing stack update") {
			batches = append(batches, []winUpdate{u})
		} else {
			rest = append(rest, u)
		}
	}
	fits := func(b []winUpdate) bool { return len(winCommand(winInstallScript(winIDs(b)))) <= winMaxCommand }
	var cur []winUpdate
	for _, u := range rest {
		if len(cur) > 0 && !fits(append(cur[:len(cur):len(cur)], u)) {
			batches = append(batches, cur)
			cur = nil
		}
		if !fits(append(cur[:len(cur):len(cur)], u)) {
			return nil, fmt.Errorf("the install of the update %q does not fit in one command line", u.Title)
		}
		cur = append(cur, u)
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches, nil
}

// winIDs joins the ids of the updates, in lower case, by commas.
func winIDs(updates []winUpdate) string {
	ids := make([]string, len(updates))
	for i, u := range updates {
		ids[i] = strings.ToLower(u.ID)
	}
	return strings.Join(ids, ",")
}

// winTitles joins the titles of the updates.
func winTitles(updates []winUpdate) string {
	titles := make([]string, len(updates))
	for i, u := range updates {
		titles[i] = u.Title
	}
	return strings.Join(titles, "; ")
}

// winDated says whether the date of a history row is a real install date: Windows leaves
// the date of some rows empty or at its zero date, in 1899.
func winDated(date string) bool {
	t, err := time.Parse(time.RFC3339Nano, date)
	return err == nil && t.Year() >= 2000
}

// win runs one script under its budget and returns the last line of its output. A script
// that runs out of its budget gives Timeout.
func (r *patchRun) win(ctx context.Context, what, script string, budget time.Duration, quiet bool) (string, *taskResult) {
	cctx, cancel := within(ctx, r.clock, budget+commandMargin)
	defer cancel()
	out, _, t := r.exec(cctx, what, winCommand(script), "powershell.exe -EncodedCommand <"+what+">",
		doOpts{quiet: quiet, ok: []int{0}, budget: budget})
	switch {
	case t != nil && t.outcome == runresult.Cancelled && ctx.Err() == nil:
		return "", &taskResult{outcome: runresult.Timeout, message: what + " ran out of its budget of " + budget.String()}
	case t != nil:
		return "", t
	}
	return lastLine(out), nil
}

// winJSON runs one script and decodes the JSON it prints into v.
func (r *patchRun) winJSON(ctx context.Context, what, script string, budget time.Duration, quiet bool, v any) *taskResult {
	line, t := r.win(ctx, what, script, budget, quiet)
	if t != nil {
		return t
	}
	if err := json.Unmarshal([]byte(line), v); err != nil {
		f := failed("the output of %s is not JSON: %v", what, err)
		return &f
	}
	return nil
}

// winOS takes the operating system from the identity the machine reported last.
func (r *patchRun) winOS() error {
	osInfo, err := r.winID.forMode(r.cfg.Mode)
	if err != nil {
		return err
	}
	r.os = &osInfo
	r.logf("# declared Windows Server %s; the machine reports Windows Server %s, build %s\n",
		r.cfg.OSVersion, osInfo.Version, osInfo.Kernel)
	return nil
}

// windows patches a Windows Server through Windows Update: it searches, installs the
// updates of the classifications and reboots while the machine asks for it, for up to
// winMaxRounds rounds. An update that failed fails the patch; an update still pending
// after the last round fails it too, unless the policy held a required reboot and the
// history shows the update installed in this run.
func (r *patchRun) windows(ctx context.Context) taskResult {
	if r.winID == nil {
		id, err := readWinIdentity(ctx, r.clock, r.s)
		switch {
		case ctx.Err() != nil:
			return taskResult{outcome: runresult.Cancelled, message: "cancelled during the read of the identity"}
		case err != nil:
			return failed("the identity of the machine was not read: %v", err)
		}
		r.winID = &id
	}
	if err := r.winOS(); err != nil {
		return refused(messageNotSupported + err.Error())
	}
	var hist winHistory
	if t := r.winJSON(ctx, "the read of the update history", winHistoryScript, scanBudget, true, &hist); t != nil {
		return *t
	}
	chosen, t := r.winPending(ctx)
	if t != nil {
		return *t
	}
	pendingBefore := len(chosen)
	p := &runresult.Patch{}
	r.setHealth(p, false)
	r.result = p
	installed, failedIDs := map[string]string{}, map[string]string{}
	prepared, held, reboots := false, false, 0
	for round := 1; ; round++ {
		before := len(installed)
		if len(chosen) > 0 {
			r.logf("# round %d: %d updates to install\n", round, len(chosen))
			if !prepared {
				if _, t := r.win(ctx, "the preparation of the install", winPrepareScript, scanBudget, true); t != nil {
					return *t
				}
				prepared = true
			}
			batches, err := winBatches(chosen)
			if err != nil {
				return failed("%v", err)
			}
			for _, b := range batches {
				t := r.winInstall(ctx, b, &hist, installed, failedIDs)
				p.PackagesChanged = len(installed)
				if t != nil {
					return *t
				}
			}
		}
		if t := r.health(ctx, p, "after the patch"); t != nil {
			return *t
		}
		if held, reboots, t = r.winReboots(ctx, p, reboots); t != nil {
			return *t
		}
		if len(chosen) == 0 {
			break
		}
		if chosen, t = r.winPending(ctx); t != nil {
			return *t
		}
		if held || len(installed) == before || round == winMaxRounds {
			break
		}
	}
	p.PendingAfter = len(chosen)
	summary := fmt.Sprintf("%d updates installed; %d were pending in %s", p.PackagesChanged, pendingBefore,
		strings.Join(r.cfg.Classifications, ","))
	switch {
	case p.Rebooted:
		summary += "; the machine rebooted"
	case held:
		summary += "; a reboot is required and the policy is " + RebootNever
	}
	var never []winUpdate
	for _, u := range chosen {
		if _, ok := installed[strings.ToLower(u.ID)]; !ok {
			never = append(never, u)
		}
	}
	switch {
	case len(failedIDs) > 0:
		return failed("%s; %s", winFailed(failedIDs), summary)
	case len(chosen) > 0 && !held:
		return failed("%d updates are still pending after the patch: %s; %s", len(chosen), winTitles(chosen), summary)
	case len(never) > 0:
		// A held reboot excuses only an update that the history shows installed in this run.
		return failed("%d updates are still pending and did not install, which the held reboot does not excuse: %s; %s",
			len(never), strings.ReplaceAll(winIDs(never), ",", ", "), summary)
	case pendingBefore == 0 && p.PackagesChanged == 0 && !p.Rebooted:
		return taskResult{outcome: runresult.NoChange, message: summary}
	}
	return taskResult{outcome: runresult.Succeeded, message: summary}
}

// winPending searches Windows Update and keeps the updates of the classifications.
func (r *patchRun) winPending(ctx context.Context) ([]winUpdate, *taskResult) {
	var s winSearch
	if t := r.winJSON(ctx, "the search for updates", winSearchScript, scanBudget, false, &s); t != nil {
		return nil, t
	}
	if s.Result != 2 {
		f := failed("the search for updates ended with the result %d", s.Result)
		return nil, &f
	}
	chosen := winSelect(r.cfg.Classifications, s.Updates)
	r.logf("# %d of %d pending updates are in %s\n", len(chosen), len(s.Updates), strings.Join(r.cfg.Classifications, ","))
	return chosen, nil
}

// winReboots reboots the machine for as long as it asks for a reboot, up to winMaxReboots
// reboots in the patch, and makes the health checks after each. Under the policy Never it
// does not reboot: held says that a reboot is required.
func (r *patchRun) winReboots(ctx context.Context, p *runresult.Patch, reboots int) (bool, int, *taskResult) {
	for {
		var c winRebootCheck
		if t := r.winJSON(ctx, "the check for a required reboot", winRebootScript, scanBudget, false, &c); t != nil {
			return false, reboots, t
		}
		if !c.WU && !c.CBS && !c.AU {
			return false, reboots, nil
		}
		p.RebootRequired = true
		if r.cfg.Reboot == RebootNever {
			return true, reboots, nil
		}
		if reboots == winMaxReboots {
			f := failed("the machine still asks for a reboot after %d reboots", reboots)
			return false, reboots, &f
		}
		if t := r.reboot(ctx, p); t != nil {
			return false, reboots, t
		}
		reboots++
		if err := r.winOS(); err != nil {
			r.logf("# %v\n", err)
		}
		if t := r.health(ctx, p, "after the reboot"); t != nil {
			return false, reboots, t
		}
	}
}

// winInstall installs one batch of updates and counts, from the rows the update history
// gained, the updates installed and the updates that failed. The install, and the read
// of the history after it, run outside the deadline of the run, so that neither stops in
// the middle of an install.
func (r *patchRun) winInstall(ctx context.Context, batch []winUpdate, hist *winHistory, installed, failedIDs map[string]string) *taskResult {
	r.logf("# install of %d updates: %s\n", len(batch), winTitles(batch))
	what := "the install of the updates"
	var result string
	applied := r.winJSON(context.WithoutCancel(ctx), what, winInstallScript(winIDs(batch)), applyBudget, false, &result)
	if applied != nil && applied.outcome == runresult.Timeout {
		applied.message = what + " did not end within " + applyWait.String() + ", and the task " + winTask + " may still run on the machine"
	}
	var after winHistory
	if t := r.winJSON(context.WithoutCancel(ctx), "the read of the update history", winHistoryScript, cleanupBudget, true, &after); t != nil {
		if applied != nil {
			return applied
		}
		return t
	}
	r.winCount(batch, hist, &after, installed, failedIDs)
	*hist = after
	switch {
	case applied != nil:
		return applied
	case strings.HasPrefix(result, "error: "):
		f := failed("the install of the updates failed on the machine: %s", strings.TrimPrefix(result, "error: "))
		return &f
	case result == "timeout":
		return &taskResult{outcome: runresult.Timeout, message: what + " did not end within " + applyBudget.String() +
			", and the task " + winTask + " may still run on the machine"}
	}
	m := winDoneRE.FindStringSubmatch(result)
	var code, n int
	var errCode, errN error
	if m != nil {
		code, errCode = strconv.Atoi(m[1])
		n, errN = strconv.Atoi(m[2])
	}
	if m == nil || errCode != nil || errN != nil {
		f := failed("the install of the updates gave an unexpected result: %q", result)
		return &f
	}
	ended := fmt.Sprintf("the install of %d updates ended with %s", n, winResult(code))
	r.logf("# %s\n", ended)
	switch code {
	case 2:
		return nil
	case 3:
		// Succeeded with errors passes only when every update of the batch installed.
		var missing []winUpdate
		for _, u := range batch {
			if _, ok := installed[strings.ToLower(u.ID)]; !ok {
				missing = append(missing, u)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		f := failed("%s, and %d updates of the batch have no successful install in the history: %s", ended,
			len(missing), winTitles(missing))
		return &f
	}
	f := failed("%s", ended)
	if len(failedIDs) > 0 {
		f = failed("%s; %s", ended, winFailed(failedIDs))
	}
	return &f
}

// winCount reads the rows of the history after the install that the history before it
// does not hold, row for row, and counts the installs of the updates of the batch. A
// successful row without an install date is not counted.
func (r *patchRun) winCount(batch []winUpdate, before, after *winHistory, installed, failedIDs map[string]string) {
	want := map[string]string{}
	for _, u := range batch {
		want[strings.ToLower(u.ID)] = u.Title
	}
	seen := map[string]int{}
	for _, e := range before.Entries {
		seen[e.key()]++
	}
	for _, e := range after.Entries {
		if k := e.key(); seen[k] > 0 {
			seen[k]--
			continue
		}
		id := strings.ToLower(e.ID)
		title, ok := want[id]
		if !ok || e.Operation != 1 {
			continue
		}
		switch {
		case e.Result == 4 || e.Result == 5:
			r.logf("# %s failed with the result %d\n", title, e.Result)
			if _, done := installed[id]; !done {
				failedIDs[id] = title
			}
		case (e.Result == 2 || e.Result == 3) && winDated(e.Date):
			installed[id] = title
			delete(failedIDs, id)
		case e.Result == 2 || e.Result == 3:
			r.logf("# %s has no install date; it is not counted\n", title)
		default:
			r.logf("# %s ended with the result %d; it is not counted\n", title, e.Result)
		}
	}
}

// winMarker reads the boot marker of a Windows machine: its boot id, else its boot time.
func (r *patchRun) winMarker(ctx context.Context) (string, *taskResult) {
	id, err := readWinIdentity(ctx, r.clock, r.s)
	if err != nil {
		if ctx.Err() != nil {
			return "", &taskResult{outcome: runresult.Cancelled, message: "cancelled during the read of the boot marker"}
		}
		f := failed("the boot marker of the machine was not read: %v", err)
		return "", &f
	}
	r.winID = &id
	switch {
	case id.BootID != "":
		return "bootid " + id.BootID, nil
	case id.LastBoot != "":
		return "boot time " + id.LastBoot, nil
	}
	f := failed("the machine reports neither a boot id nor a boot time")
	return "", &f
}

// windowsFacts reads the facts of a Windows Server: its identity, from which the
// fingerprint and the operating system come, and the updates Windows Update offers it,
// stored as findings. A search that fails fails the run, with no findings file. id is
// the identity already read, nil when none was; lead starts the message of the result.
func windowsFacts(ctx context.Context, cfg Config, env Env, s *scanSession, check *hostKeyCheck,
	lead string, id *winIdentity) taskResult {
	return windowsFactsAs(ctx, cfg, env, TaskFacts, s, check, lead, id)
}

// windowsFactsAs is windowsFacts for the task named, facts or enrol: task names the
// completion marker.
func windowsFactsAs(ctx context.Context, cfg Config, env Env, task string, s *scanSession, check *hostKeyCheck,
	lead string, id *winIdentity) taskResult {
	clock := envClock(env)
	cancelled := taskResult{outcome: runresult.Cancelled, message: "cancelled while the facts were read"}
	if id == nil {
		read, err := readWinIdentity(ctx, clock, s)
		switch {
		case ctx.Err() != nil:
			return cancelled
		case err != nil:
			return failed("the identity of the machine was not read: %v", err)
		}
		id = &read
	}
	fp := id.fingerprint()
	if FingerprintMismatch(cfg.ExpectedFingerprint, fp) {
		return taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + cfg.Address +
			" reports another fingerprint than the one the inventory knows"}
	}
	osInfo, err := id.forMode(cfg.Mode)
	if err != nil {
		return refused(messageNotSupported + err.Error())
	}
	search, problem := winSearchFacts(ctx, clock, s)
	if ctx.Err() != nil {
		return cancelled
	}
	if problem != "" {
		return failed("the pending updates were not read: %s", problem)
	}
	findings := Findings{Schema: FindingsSchema, Machine: cfg.Machine.String(),
		DatabaseVersion: clock.Now().UTC().Format(time.RFC3339), Vulnerabilities: make([]Finding, 0, len(search.Updates))}
	for _, u := range search.Updates {
		f := Finding{ID: u.ID, Package: u.Title, InstalledVersion: osInfo.Kernel, Severity: winSeverity(u.Severity)}
		if winDated(u.Published) {
			f.PublishedAt = u.Published
		}
		if len(u.KB) > 0 {
			f.ID, f.FixedVersion = "KB"+u.KB[0], "KB"+u.KB[0]
		}
		findings.Vulnerabilities = append(findings.Vulnerabilities, f)
	}
	data, err := json.Marshal(findings)
	if err != nil {
		return failed("%s was not encoded: %v", FileWindowsFindings, err)
	}
	if err := os.WriteFile(filepath.Join(env.WorkDir, FileWindowsFindings), data, 0o600); err != nil {
		return failed("%s was not written: %v", FileWindowsFindings, err)
	}
	return factsDone(env, task, check, lead, fp, osInfo, fmt.Sprintf("; %d updates are pending", len(search.Updates)),
		file{kind: KindFindings, name: FileWindowsFindings})
}

// winSearchFacts searches Windows Update for the facts; problem says why it gave no list.
func winSearchFacts(ctx context.Context, c clock, s *scanSession) (winSearch, string) {
	var search winSearch
	cctx, cancel := within(ctx, c, scanBudget)
	defer cancel()
	out := &limitBuffer{max: maxPatchOutput}
	code, stderr, err := s.run(cctx, winCommand(winSearchScript), nil, out)
	switch {
	case err != nil:
		return search, err.Error()
	case out.over:
		return search, fmt.Sprintf("the list is larger than %d MiB", maxPatchOutput>>20)
	case code != 0:
		return search, fmt.Sprintf("the search exited %d: %s", code, lastLine(stderr))
	}
	if err := json.Unmarshal([]byte(lastLine(out.b.String())), &search); err != nil {
		return search, "the list is not JSON: " + err.Error()
	}
	if search.Result != 2 {
		return search, fmt.Sprintf("the search ended with the result %d", search.Result)
	}
	return search, ""
}

// envClock is the clock of the run: the one the environment gives, else the wall clock.
func envClock(env Env) clock {
	if env.clock != nil {
		return env.clock
	}
	return wallClock{}
}

// winSeverity maps the severity of Microsoft to the severity of a finding; an update
// without one, or with one Microsoft does not define, is unknown.
func winSeverity(msrc string) string {
	switch msrc {
	case "Critical":
		return "critical"
	case "Important":
		return "high"
	case "Moderate":
		return "medium"
	case "Low":
		return "low"
	}
	return "unknown"
}
