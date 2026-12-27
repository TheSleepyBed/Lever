# windows-verify.ps1 - P1-13 Windows real-machine verification pack.
# Pure ASCII on purpose (PowerShell 5.1 reads BOM-less files as ANSI).
#
# Measures, on the user's real Windows machine:
#   1. Private Bytes / Working Set / Commit of a probe process tree.
#   2. Job Object whole-tree kill: children spawned by a job member
#      must die when the job is terminated / handle closed
#      (JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE).
#   3. Shell semantics spot-checks: powershell vs pwsh vs wsl vs
#      git-bash availability and exit-code behavior (P1-06).
#
# Output: windows-verify-report.json next to this script (plus console
# summary). Send the JSON back so resource thresholds (P5-07) can be
# filled with real numbers. Nothing here needs admin rights; nothing
# is installed; probe processes are cleaned up even on failure.
#
# Usage:  powershell -NoProfile -ExecutionPolicy Bypass -File .\windows-verify.ps1
# Optional: -AgentExe .\agent-windows.exe  (also measure the agent)

param(
    [string]$AgentExe = "",
    [int]$ProbeMemoryMB = 64,
    [int]$SettleSeconds = 3
)

$ErrorActionPreference = "Continue"
$report = [ordered]@{
    generated_at   = (Get-Date).ToString("o")
    os             = [System.Environment]::OSVersion.VersionString
    powershell     = $PSVersionTable.PSVersion.ToString()
    is_64bit_os    = [System.Environment]::Is64BitOperatingSystem
    total_ram_mb   = [math]::Round((Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory / 1MB)
    free_ram_mb    = [math]::Round((Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory / 1KB)
    probe          = $null
    job_object     = $null
    shells         = @{}
    agent          = $null
    notes          = @()
}

function Get-ProcMetrics {
    param([int]$ProcessId, [string]$Label)
    try {
        $p = Get-Process -Id $ProcessId -ErrorAction Stop
        $perf = Get-CimInstance Win32_PerfFormattedData_PerfProc_Process -Filter "IDProcess=$ProcessId" -ErrorAction SilentlyContinue
        return [ordered]@{
            label            = $Label
            pid              = $ProcessId
            working_set_mb   = [math]::Round($p.WorkingSet64 / 1MB, 1)
            private_bytes_mb = [math]::Round($p.PrivateMemorySize64 / 1MB, 1)
            paged_mb         = [math]::Round($p.PagedMemorySize64 / 1MB, 1)
            virtual_mb       = [math]::Round($p.VirtualMemorySize64 / 1MB, 1)
            page_faults      = if ($perf) { $perf.PageFaultsPersec } else { $null }
            handle_count     = $p.HandleCount
            thread_count     = $p.Threads.Count
        }
    } catch {
        return [ordered]@{ label = $Label; pid = $ProcessId; error = $_.Exception.Message }
    }
}

# --- 1. Probe process: allocate memory, spawn a child, measure both ---
$probeScript = @"
`$buf = New-Object byte[] ($ProbeMemoryMB * 1MB)
for (`$i = 0; `$i -lt `$buf.Length; `$i += 4096) { `$buf[`$i] = 1 }
`$child = Start-Process powershell -ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 120' -PassThru -WindowStyle Hidden
Write-Output `$child.Id
Start-Sleep -Seconds 120
"@
$probeFile = Join-Path $env:TEMP "pa-probe.ps1"
Set-Content -Path $probeFile -Value $probeScript -Encoding ASCII
$probe = $null
$childPid = $null
try {
    $probeOut = Join-Path $env:TEMP "pa-probe.out"
    $probe = Start-Process powershell -ArgumentList '-NoProfile','-ExecutionPolicy','Bypass','-File',$probeFile `
        -PassThru -WindowStyle Hidden -RedirectStandardOutput $probeOut
    Start-Sleep -Seconds $SettleSeconds
    if (Test-Path $probeOut) {
        $childPid = [int]((Get-Content $probeOut -First 1).Trim())
    }
    $report.probe = [ordered]@{
        requested_mb = $ProbeMemoryMB
        parent       = Get-ProcMetrics -ProcessId $probe.Id -Label "probe-parent"
        child        = if ($childPid) { Get-ProcMetrics -ProcessId $childPid -Label "probe-child" } else { $null }
    }
} catch {
    $report.notes += "probe failed: $($_.Exception.Message)"
} finally {
    if ($childPid) { Stop-Process -Id $childPid -Force -ErrorAction SilentlyContinue }
    if ($probe) { Stop-Process -Id $probe.Id -Force -ErrorAction SilentlyContinue }
    Remove-Item $probeFile -Force -ErrorAction SilentlyContinue
}

# --- 2. Job Object whole-tree kill via a small C# helper ---
$jobCode = @'
using System;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Threading;

public static class JobProbe {
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode)]
    static extern IntPtr CreateJobObject(IntPtr attrs, string name);
    [DllImport("kernel32.dll")]
    static extern bool SetInformationJobObject(IntPtr job, int infoClass, IntPtr info, uint length);
    [DllImport("kernel32.dll")]
    static extern bool AssignProcessToJobObject(IntPtr job, IntPtr process);
    [DllImport("kernel32.dll")]
    static extern bool CloseHandle(IntPtr h);

    [StructLayout(LayoutKind.Sequential)]
    struct JOBOBJECT_BASIC_LIMIT_INFORMATION {
        public long PerProcessUserTimeLimit;
        public long PerJobUserTimeLimit;
        public uint LimitFlags;
        public UIntPtr MinimumWorkingSetSize;
        public UIntPtr MaximumWorkingSetSize;
        public uint ActiveProcessLimit;
        public UIntPtr Affinity;
        public uint PriorityClass;
        public uint SchedulingClass;
    }
    [StructLayout(LayoutKind.Sequential)]
    struct IO_COUNTERS {
        public ulong ReadOperationCount, WriteOperationCount, OtherOperationCount;
        public ulong ReadTransferCount, WriteTransferCount, OtherTransferCount;
    }
    [StructLayout(LayoutKind.Sequential)]
    struct JOBOBJECT_EXTENDED_LIMIT_INFORMATION {
        public JOBOBJECT_BASIC_LIMIT_INFORMATION BasicLimitInformation;
        public IO_COUNTERS IoInfo;
        public UIntPtr ProcessMemoryLimit;
        public UIntPtr JobMemoryLimit;
        public UIntPtr PeakProcessMemoryUsed;
        public UIntPtr PeakJobMemoryUsed;
    }

    const uint JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE = 0x2000;
    const int JobObjectExtendedLimitInformation = 9;

    // Starts powershell (which starts a sleeping child) inside a job,
    // closes the job handle, and reports whether both died.
    public static string Run() {
        IntPtr job = CreateJobObject(IntPtr.Zero, null);
        if (job == IntPtr.Zero) return "CreateJobObject failed: " + Marshal.GetLastWin32Error();
        var info = new JOBOBJECT_EXTENDED_LIMIT_INFORMATION();
        info.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        int size = Marshal.SizeOf(info);
        IntPtr ptr = Marshal.AllocHGlobal(size);
        Marshal.StructureToPtr(info, ptr, false);
        bool ok = SetInformationJobObject(job, JobObjectExtendedLimitInformation, ptr, (uint)size);
        Marshal.FreeHGlobal(ptr);
        if (!ok) return "SetInformationJobObject failed: " + Marshal.GetLastWin32Error();

        var psi = new ProcessStartInfo("powershell.exe",
            "-NoProfile -Command \"$c = Start-Process powershell -ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 120' -PassThru -WindowStyle Hidden; Write-Output $c.Id; Start-Sleep -Seconds 120\"");
        psi.UseShellExecute = false;
        psi.RedirectStandardOutput = true;
        psi.CreateNoWindow = true;
        Process parent = Process.Start(psi);
        if (!AssignProcessToJobObject(job, parent.Handle))
            return "AssignProcessToJobObject failed: " + Marshal.GetLastWin32Error();

        string line = parent.StandardOutput.ReadLine();
        int childPid = 0;
        int.TryParse((line ?? "").Trim(), out childPid);
        Thread.Sleep(1000);

        // Closing the last job handle must kill the whole tree.
        CloseHandle(job);
        bool parentDied = parent.WaitForExit(5000);
        bool childDied = false;
        if (childPid > 0) {
            for (int i = 0; i < 50 && !childDied; i++) {
                try { Process.GetProcessById(childPid); Thread.Sleep(100); }
                catch { childDied = true; }
            }
            if (!childDied) {
                try { Process.GetProcessById(childPid).Kill(); } catch { }
            }
        }
        return string.Format("parent_died={0} child_pid={1} child_died={2}",
            parentDied, childPid, childDied);
    }
}
'@
try {
    Add-Type -TypeDefinition $jobCode -Language CSharp -ErrorAction Stop
    $jobResult = [JobProbe]::Run()
    $report.job_object = [ordered]@{
        kill_on_job_close = $jobResult
        tree_kill_ok      = ($jobResult -match "parent_died=True" -and $jobResult -match "child_died=True")
    }
} catch {
    $report.job_object = [ordered]@{ error = $_.Exception.Message }
    $report.notes += "job object probe failed; check the error field"
}

# --- 3. Shell availability + exit-code semantics (P1-06) ---
$shellChecks = @(
    @{ name = "powershell"; exe = "powershell.exe"; args = @('-NoProfile','-NonInteractive','-Command','exit 7') },
    @{ name = "pwsh";       exe = "pwsh.exe";       args = @('-NoProfile','-NonInteractive','-Command','exit 7') },
    @{ name = "wsl";        exe = "wsl.exe";        args = @('--','bash','-lc','exit 7') },
    @{ name = "gitbash";    exe = "bash.exe";       args = @('-lc','exit 7') }
)
foreach ($check in $shellChecks) {
    $found = Get-Command $check.exe -ErrorAction SilentlyContinue
    if (-not $found) {
        $report.shells[$check.name] = [ordered]@{ found = $false }
        continue
    }
    try {
        $p = Start-Process $found.Source -ArgumentList $check.args -PassThru -Wait -WindowStyle Hidden
        $report.shells[$check.name] = [ordered]@{
            found     = $true
            path      = $found.Source
            exit_code = $p.ExitCode
            exit_code_ok = ($p.ExitCode -eq 7)
        }
    } catch {
        $report.shells[$check.name] = [ordered]@{ found = $true; path = $found.Source; error = $_.Exception.Message }
    }
}

# --- 4. Optional: measure the agent binary itself ---
if ($AgentExe -and (Test-Path $AgentExe)) {
    try {
        $agent = Start-Process $AgentExe -PassThru -WindowStyle Hidden
        Start-Sleep -Seconds $SettleSeconds
        $report.agent = Get-ProcMetrics -ProcessId $agent.Id -Label "agent"
        Stop-Process -Id $agent.Id -Force -ErrorAction SilentlyContinue
    } catch {
        $report.agent = [ordered]@{ error = $_.Exception.Message }
    }
}

$outPath = Join-Path $PSScriptRoot "windows-verify-report.json"
$report | ConvertTo-Json -Depth 6 | Set-Content -Path $outPath -Encoding ASCII
Write-Host "Report written to $outPath"
Write-Host ($report | ConvertTo-Json -Depth 6)
