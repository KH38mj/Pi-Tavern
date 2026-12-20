param()

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try {
    [Console]::InputEncoding = New-Object System.Text.UTF8Encoding($false)
    [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
} catch { }

$desktop = Join-Path $env:USERPROFILE 'Desktop'
$inDir = Join-Path $desktop 'input'
$outDir = Join-Path $desktop 'output'
$progressPath = Join-Path $outDir 'progress.txt'
$reportPath = Join-Path $outDir 'sandbox-report.json'
$donePath = Join-Path $outDir 'sandbox-done.txt'

function Write-Log([string]$message) {
    try {
        Add-Content -LiteralPath $progressPath -Value ("[{0}] {1}" -f (Get-Date -Format 'HH:mm:ss.fff'), $message) -Encoding UTF8
    } catch { }
}

function Write-Diag([string]$message) {
    try { [IO.File]::AppendAllText($progressPath, ("[DIAG {0}] {1}`r`n" -f (Get-Date -Format 'HH:mm:ss.fff'), $message), (New-Object System.Text.UTF8Encoding($false))) } catch { }
}

function Escape-JsonString([string]$text) {
    $builder = New-Object System.Text.StringBuilder
    [void]$builder.Append('"')
    foreach ($ch in $text.ToCharArray()) {
        $code = [int]$ch
        if ($code -eq 34) { [void]$builder.Append('\"') }
        elseif ($code -eq 92) { [void]$builder.Append('\\') }
        elseif ($code -eq 8) { [void]$builder.Append('\b') }
        elseif ($code -eq 12) { [void]$builder.Append('\f') }
        elseif ($code -eq 10) { [void]$builder.Append('\n') }
        elseif ($code -eq 13) { [void]$builder.Append('\r') }
        elseif ($code -eq 9) { [void]$builder.Append('\t') }
        elseif ($code -lt 32) { [void]$builder.Append(('\u{0:x4}' -f $code)) }
        else { [void]$builder.Append($ch) }
    }
    [void]$builder.Append('"')
    return $builder.ToString()
}

function Convert-ToJson([object]$value) {
    if ($null -eq $value) { return 'null' }
    if ($value -is [bool]) { if ($value) { return 'true' } else { return 'false' } }
    if ($value -is [string]) { return (Escape-JsonString $value) }
    if ($value -is [int] -or $value -is [long] -or $value -is [int16] -or $value -is [byte]) {
        return ([Convert]::ToString($value, [Globalization.CultureInfo]::InvariantCulture))
    }
    if ($value -is [double] -or $value -is [single] -or $value -is [decimal]) {
        $number = [double]$value
        if ([double]::IsNaN($number) -or [double]::IsInfinity($number)) { return 'null' }
        return $number.ToString('R', [Globalization.CultureInfo]::InvariantCulture)
    }
    if ($value -is [System.Collections.IDictionary]) {
        $parts = @()
        foreach ($key in $value.Keys) {
            $parts += ((Escape-JsonString ([string]$key)) + ':' + (Convert-ToJson $value[$key]))
        }
        return ('{' + ($parts -join ',') + '}')
    }
    if ($value -is [System.Collections.IEnumerable]) {
        $items = @()
        foreach ($item in $value) { $items += (Convert-ToJson $item) }
        return ('[' + ($items -join ',') + ']')
    }
    return (Escape-JsonString ([string]$value))
}

function Write-JsonFile([object]$object, [string]$path) {
    Write-Diag 'json: begin'
    $json = Convert-ToJson $object
    Write-Diag ("json: converted len={0}" -f $json.Length)
    [IO.File]::WriteAllText($path, $json, (New-Object System.Text.UTF8Encoding($false)))
    Write-Diag 'json: written'
}

function Normalize-Path([string]$value) {
    if ([string]::IsNullOrWhiteSpace($value)) { return '' }
    return [IO.Path]::GetFullPath($value).TrimEnd('\')
}

function Same-Path([string]$left, [string]$right) {
    if ([string]::IsNullOrWhiteSpace($left) -or [string]::IsNullOrWhiteSpace($right)) { return $false }
    return ((Normalize-Path $left) -ieq (Normalize-Path $right))
}

function Test-TcpConnect([string]$targetHost, [int]$port, [int]$timeoutMs) {
    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $result = $client.BeginConnect($targetHost, $port, $null, $null)
        if (-not $result.AsyncWaitHandle.WaitOne($timeoutMs)) { return $false }
        $client.EndConnect($result)
        return $true
    } catch {
        return $false
    } finally {
        try { $client.Close() } catch { }
    }
}

function Get-ProcessTreeIds([int]$rootProcessId) {
    $all = @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Select-Object ProcessId, ParentProcessId)
    $ids = New-Object 'System.Collections.Generic.HashSet[int]'
    [void]$ids.Add($rootProcessId)
    $changed = $true
    while ($changed) {
        $changed = $false
        foreach ($item in $all) {
            $childId = [int]$item.ProcessId
            $parentId = [int]$item.ParentProcessId
            if ($ids.Contains($parentId) -and -not $ids.Contains($childId)) {
                [void]$ids.Add($childId)
                $changed = $true
            }
        }
    }
    return @($ids)
}

function Get-MemorySample([int]$rootProcessId) {
    $ids = @(Get-ProcessTreeIds $rootProcessId)
    [int64]$privateBytes = 0
    [int64]$peakBytes = 0
    [int64]$rssBytes = 0
    $names = @()
    $count = 0
    foreach ($processId in $ids) {
        $item = Get-Process -Id $processId -ErrorAction SilentlyContinue
        if ($null -ne $item) {
            $count += 1
            $names += [string]$item.ProcessName
            $privateBytes += [int64]$item.PrivateMemorySize64
            $peakBytes += [int64]$item.PeakWorkingSet64
            $rssBytes += [int64]$item.WorkingSet64
        }
    }
    return [ordered]@{
        processCount = $count
        processNames = @($names)
        privateBytes = $privateBytes
        peakWorkingSetBytes = $peakBytes
        rssBytes = $rssBytes
    }
}

$report = [ordered]@{
    schema = 1
    generatedAt = (Get-Date).ToString('o')
    probe = 'B0 Windows Sandbox clean-host probe'
    passed = $false
    error = $null
}
$runResults = @()
$activeProc = $null
$activeStderrTask = $null

try {
    Write-Log 'starting B0 sandbox probe'
    $meta = Get-Content -Raw -LiteralPath (Join-Path $inDir 'input-meta.json') | ConvertFrom-Json
    $runsRequested = [int]$meta.runs
    $idleSeconds = [int]$meta.idleSeconds
    $timeoutSeconds = [int]$meta.timeoutSeconds

    $os = Get-CimInstance Win32_OperatingSystem
    $commands = [ordered]@{}
    foreach ($name in @('node', 'npm', 'npx', 'pi')) {
        $found = Get-Command $name -ErrorAction SilentlyContinue
        $commands[$name] = if ($null -ne $found) { [string]$found.Source } else { $null }
    }
    $users = @(Get-ChildItem -LiteralPath 'C:\Users' -Name -ErrorAction Stop)
    $sandboxProfiles = @('ContainerAdministrator', 'ContainerUser', 'Public', 'WDAGUtilityAccount')
    $hasHostProfile = @($users | Where-Object { $_ -notin $sandboxProfiles }).Count -gt 0
    $desktopItems = @(Get-ChildItem -LiteralPath $desktop -Name)
    $presence = [ordered]@{
        nodeProgramFiles = (Test-Path -LiteralPath 'C:\Program Files\nodejs')
        userPiDir = (Test-Path -LiteralPath (Join-Path $env:USERPROFILE '.pi'))
        roamingNpmDir = (Test-Path -LiteralPath (Join-Path $env:APPDATA 'npm'))
        hostUserProfile = $hasHostProfile
    }
    $networkChecks = @()
    foreach ($target in @(@{ host = '1.1.1.1'; port = 443 }, @{ host = '8.8.8.8'; port = 443 })) {
        $connected = Test-TcpConnect $target.host $target.port 1500
        $networkChecks += [ordered]@{ host = $target.host; port = $target.port; connected = $connected }
    }
    $adapters = @()
    try {
        $adapters = @(Get-NetAdapter -ErrorAction Stop | ForEach-Object {
            [ordered]@{ name = [string]$_.Name; status = [string]$_.Status; linkSpeed = [string]$_.LinkSpeed }
        })
    } catch { $adapters = @() }

    $commandValues = @($commands.Values | Where-Object { $null -ne $_ -and $_ -ne '' })
    $presenceFailures = @($presence.Values | Where-Object { $_ -eq $true })
    $networkConnected = @($networkChecks | Where-Object { $_.connected -eq $true }).Count -gt 0
    $clean = ($commandValues.Count -eq 0) -and ($presenceFailures.Count -eq 0)
    $offline = -not $networkConnected

    $report.sandbox = [ordered]@{
        user = ((whoami).Trim())
        computerName = [string]$env:COMPUTERNAME
        userProfile = [string]$env:USERPROFILE
        path = [string]$env:PATH
        osCaption = [string]$os.Caption
        osVersion = [string]$os.Version
        osBuild = [string]$os.BuildNumber
        commands = $commands
        presence = $presence
        users = @($users)
        desktopItems = @($desktopItems)
        adapters = @($adapters)
        networkChecks = @($networkChecks)
        cleanNoGlobalNodePiNpm = $clean
        offlineNoTcpEgress = $offline
    }
    Write-Log ("environment: clean={0} offline={1} user={2} users={3}" -f $clean, $offline, $report.sandbox.user, ($users -join ','))

    if (-not $clean) { throw "sandbox is not a clean Node/Pi-free environment: commands=$($commandValues -join ',') presence=$($presenceFailures -join ',') users=$($users -join ',')" }
    if (-not $offline) { throw 'sandbox networking is unexpectedly reachable' }

    $zipPath = Join-Path $inDir 'runtime.zip'
    $zipHash = (Get-FileHash -LiteralPath $zipPath -Algorithm SHA256).Hash.ToLower()
    $zipMatches = ($zipHash -eq ([string]$meta.zipSha256).ToLower())
    if (-not $zipMatches) { throw 'runtime.zip SHA-256 mismatch' }

    $chinese = -join ([char[]]@(0x63A2, 0x9488, 0x6C99, 0x7BB1))
    $base = "C:\b0 $chinese"
    if (Test-Path -LiteralPath $base) { Remove-Item -LiteralPath $base -Recurse -Force }
    $extractRoot = Join-Path $base 'run time probe'
    New-Item -ItemType Directory -Path $extractRoot -Force | Out-Null
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    Write-Log "extracting runtime.zip to $extractRoot"
    $extractWatch = [Diagnostics.Stopwatch]::StartNew()
    [IO.Compression.ZipFile]::ExtractToDirectory($zipPath, $extractRoot)
    $extractWatch.Stop()
    $runtimeDir = Join-Path $extractRoot 'runtime'
    $manifestPath = Join-Path $runtimeDir 'manifest.json'
    if (-not (Test-Path -LiteralPath $manifestPath)) { throw 'manifest.json missing after extraction' }
    $manifestHash = (Get-FileHash -LiteralPath $manifestPath -Algorithm SHA256).Hash.ToLower()
    $nodePath = Join-Path $runtimeDir 'node\node.exe'
    $entryPath = Join-Path $runtimeDir 'pi\dist\bundle\cli.js'
    $extPath = Join-Path $runtimeDir ([string]$meta.expectedExtensionRelative)
    $nodeHash = (Get-FileHash -LiteralPath $nodePath -Algorithm SHA256).Hash.ToLower()
    $entryHash = (Get-FileHash -LiteralPath $entryPath -Algorithm SHA256).Hash.ToLower()
    $extHash = (Get-FileHash -LiteralPath $extPath -Algorithm SHA256).Hash.ToLower()
    $manifestMatches = ($manifestHash -eq ([string]$meta.manifestSha256).ToLower())
    $nodeMatches = ($nodeHash -eq ([string]$meta.manifestNodeSha256).ToLower())
    $entryMatches = ($entryHash -eq ([string]$meta.manifestPiSha256).ToLower())
    $extMatches = ($extHash -eq ([string]$meta.expectedExtensionSha256).ToLower())
    $totalBytes = (Get-ChildItem -LiteralPath $runtimeDir -Recurse -File | Measure-Object -Property Length -Sum).Sum
    $fileCount = (Get-ChildItem -LiteralPath $runtimeDir -Recurse -File | Measure-Object).Count
    $report.archive = [ordered]@{
        zipBytes = (Get-Item -LiteralPath $zipPath).Length
        zipSha256 = $zipHash
        zipMatches = $zipMatches
        extractionMs = [math]::Round($extractWatch.Elapsed.TotalMilliseconds, 1)
        extractedRuntimeBytes = [int64]$totalBytes
        extractedRuntimeFileCount = $fileCount
        manifestMatches = $manifestMatches
        nodeShaMatches = $nodeMatches
        piEntryShaMatches = $entryMatches
        extensionShaMatches = $extMatches
        extractPath = $extractRoot
        runtimePath = $runtimeDir
    }
    Write-Log ("archive: zip={0} bytes={1} files={2} extractionMs={3}" -f $zipMatches, $totalBytes, $fileCount, $report.archive.extractionMs)
    if (-not ($manifestMatches -and $nodeMatches -and $entryMatches -and $extMatches)) { throw 'extracted runtime hash mismatch' }

    $profiles = Join-Path $base 'profiles'
    $homeDir = Join-Path $profiles 'home'
    $tempDir = Join-Path $profiles 'tmp'
    $cwdDir = Join-Path $profiles 'cwd'
    $agentDir = Join-Path $profiles 'agent'
    $sentinelDir = Join-Path $profiles 'sentinel'
    $appDataDir = Join-Path $homeDir 'AppData\Roaming'
    $localAppDataDir = Join-Path $homeDir 'AppData\Local'
    foreach ($dir in @($profiles, $homeDir, $tempDir, $cwdDir, $agentDir, $sentinelDir, $appDataDir, $localAppDataDir)) {
        New-Item -ItemType Directory -Path $dir -Force | Out-Null
    }
    $fixture = '{"providers":{"pt-qa":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai-completions","apiKey":"fixture-only","models":[{"id":"probe","name":"QA probe"}]}}}'
    [IO.File]::WriteAllText((Join-Path $agentDir 'models.json'), $fixture, (New-Object System.Text.UTF8Encoding($false)))
    Copy-Item -LiteralPath 'C:\Windows\System32\where.exe' -Destination (Join-Path $sentinelDir 'node.exe')
    $dummyCmd = "@echo off`r`nexit /b 99`r`n"
    [IO.File]::WriteAllText((Join-Path $sentinelDir 'pi.cmd'), $dummyCmd, [Text.Encoding]::ASCII)
    [IO.File]::WriteAllText((Join-Path $sentinelDir 'npm.cmd'), $dummyCmd, [Text.Encoding]::ASCII)

    $report.fixture = [ordered]@{
        provider = 'pt-qa'
        modelId = 'probe'
        baseUrl = 'http://127.0.0.1:1/v1'
        apiKey = 'fixture-only'
        sentinelNodeIsWhereExe = $true
        noPromptSent = $true
    }

    $childEnv = [ordered]@{
        SystemRoot = [string]$env:SystemRoot
        WINDIR = [string]$env:WINDIR
        SystemDrive = [string]$env:SystemDrive
        COMSPEC = [string]$env:COMSPEC
        PATHEXT = [string]$env:PATHEXT
        OS = 'Windows_NT'
        HOME = $homeDir
        USERPROFILE = $homeDir
        APPDATA = $appDataDir
        LOCALAPPDATA = $localAppDataDir
        TEMP = $tempDir
        TMP = $tempDir
        PATH = $sentinelDir
        PI_CODING_AGENT_DIR = $agentDir
        PI_OFFLINE = '1'
    }

    $commandsToSend = @(
        '{"id":"b0-state","type":"get_state"}',
        '{"id":"b0-models","type":"get_available_models"}',
        '{"id":"b0-commands","type":"get_commands"}'
    )

    for ($runIndex = 1; $runIndex -le $runsRequested; $runIndex++) {
        $kind = if ($runIndex -eq 1) { 'first' } else { 'restart' }
        $thisIdle = if ($runIndex -eq 1) { $idleSeconds } else { 0 }
        Write-Log ("run {0}/{1} kind={2}" -f $runIndex, $runsRequested, $kind)

        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = $nodePath
        $psi.Arguments = '"' + $entryPath + '" --mode rpc --no-session --no-builtin-tools --no-context-files --no-skills -e "' + $extPath + '"'
        $psi.WorkingDirectory = $cwdDir
        $psi.UseShellExecute = $false
        $psi.RedirectStandardInput = $true
        $psi.RedirectStandardOutput = $true
        $psi.RedirectStandardError = $true
        $psi.CreateNoWindow = $true
        $psi.StandardOutputEncoding = New-Object System.Text.UTF8Encoding($false)
        $psi.StandardErrorEncoding = New-Object System.Text.UTF8Encoding($false)
        $psi.EnvironmentVariables.Clear()
        foreach ($key in $childEnv.Keys) { $psi.EnvironmentVariables[$key] = [string]$childEnv[$key] }
        $proc = New-Object System.Diagnostics.Process
        $proc.StartInfo = $psi

        $watch = [Diagnostics.Stopwatch]::StartNew()
        [void]$proc.Start()
        $activeProc = $proc
        Write-Log ("run {0} started pid={1}" -f $runIndex, $proc.Id)
        $stderrTask = $proc.StandardError.ReadToEndAsync()
        $activeStderrTask = $stderrTask
        $stdinEncoding = New-Object System.Text.UTF8Encoding($false)
        $stdinText = (($commandsToSend -join "`n") + "`n")
        $stdinBytes = $stdinEncoding.GetBytes($stdinText)
        $proc.StandardInput.BaseStream.Write($stdinBytes, 0, $stdinBytes.Length)
        $proc.StandardInput.BaseStream.Flush()

        $pending = @{ 'b0-state' = 'get_state'; 'b0-models' = 'get_available_models'; 'b0-commands' = 'get_commands' }
        $responses = @{}
        $extraRecords = 0
        while ($pending.Count -gt 0) {
            $remaining = $timeoutSeconds - $watch.Elapsed.TotalSeconds
            if ($remaining -le 0) { throw ("run {0}: timeout waiting for RPC responses: {1}" -f $runIndex, (($pending.Keys | Sort-Object) -join ',')) }
            $readTask = $proc.StandardOutput.ReadLineAsync()
            $waitMs = [int][math]::Ceiling($remaining * 1000)
            if ($waitMs -lt 1) { $waitMs = 1 }
            if (-not $readTask.Wait($waitMs)) { throw ("run {0}: timeout reading RPC stdout" -f $runIndex) }
            $line = $readTask.Result
            if ($null -eq $line) {
                $exitNote = if ($proc.HasExited) { [string]$proc.ExitCode } else { 'running' }
                $errNote = ''
                try { if ($stderrTask.Wait(2000)) { $errNote = [string]$stderrTask.Result } } catch { }
                throw ("run {0}: Pi closed stdout before responses arrived; exit={1}; stderr={2}" -f $runIndex, $exitNote, $errNote.Substring(0, [math]::Min(500, $errNote.Length)))
            }
            $elapsedMs = [math]::Round($watch.Elapsed.TotalMilliseconds, 2)
            try { $record = $line | ConvertFrom-Json } catch { throw ("run {0}: non-JSON stdout record: {1}" -f $runIndex, $line.Substring(0, [math]::Min(160, $line.Length))) }
            if ([string]$record.type -ne 'response') { $extraRecords += 1; continue }
            $recordId = [string]$record.id
            if (-not $pending.ContainsKey($recordId)) { throw ("run {0}: unexpected response id '{1}'; record={2}" -f $runIndex, $recordId, $line.Substring(0, [math]::Min(300, $line.Length))) }
            $expectedCommand = $pending[$recordId]
            $pending.Remove($recordId)
            if ([string]$record.command -ne $expectedCommand -or -not $record.success) {
                throw ("run {0}: RPC command failed: {1}" -f $runIndex, ($line.Substring(0, [math]::Min(300, $line.Length))))
            }
            $responses[$expectedCommand] = [ordered]@{ elapsedMs = $elapsedMs; record = $record }
        }

        $stateData = $responses['get_state'].record.data
        $stateModel = ("{0}/{1}" -f [string]$stateData.model.provider, [string]$stateData.model.id)
        if ($stateModel -ne 'pt-qa/probe') { throw ("run {0}: get_state did not use synthetic fixture model: {1}" -f $runIndex, $stateModel) }
        $models = @($responses['get_available_models'].record.data.models)
        $fixtureFound = @($models | Where-Object { [string]$_.provider -eq 'pt-qa' -and [string]$_.id -eq 'probe' }).Count -gt 0
        if (-not $fixtureFound) { throw ("run {0}: get_available_models omitted the synthetic fixture" -f $runIndex) }
        $commandList = @($responses['get_commands'].record.data.commands)
        $probeCommand = $commandList | Where-Object { [string]$_.name -eq 'b0-probe' } | Select-Object -First 1
        if ($null -eq $probeCommand -or [string]$probeCommand.source -ne 'extension') { throw ("run {0}: trusted probe extension command was not discovered" -f $runIndex) }
        $sourcePath = [string]$probeCommand.sourceInfo.path
        if (-not (Same-Path $sourcePath $extPath)) { throw ("run {0}: extension source path mismatch: {1}" -f $runIndex, $sourcePath) }

        Start-Sleep -Milliseconds 250
        if ($proc.HasExited) { throw ("run {0}: Pi exited early with code {1}" -f $runIndex, $proc.ExitCode) }
        $rootCim = Get-CimInstance Win32_Process -Filter ("ProcessId = {0}" -f $proc.Id) -ErrorAction SilentlyContinue | Select-Object -First 1
        $exePath = if ($null -ne $rootCim) { [string]$rootCim.ExecutablePath } else { '' }
        $cmdLine = if ($null -ne $rootCim) { [string]$rootCim.CommandLine } else { '' }
        $usesBundledNode = Same-Path $exePath $nodePath
        $usesBundledCli = $cmdLine.IndexOf((Normalize-Path $entryPath), [StringComparison]::OrdinalIgnoreCase) -ge 0
        if (-not ($usesBundledNode -and $usesBundledCli)) {
            throw ("run {0}: child process is not bundled node/CLI: exe={1} cmd={2}" -f $runIndex, $exePath, $cmdLine)
        }
        $readyMemory = Get-MemorySample $proc.Id
        $runResult = [ordered]@{
            runIndex = $runIndex
            kind = $kind
            spawnToStateResponseMs = $responses['get_state'].elapsedMs
            spawnToModelsResponseMs = $responses['get_available_models'].elapsedMs
            spawnToCommandsResponseMs = $responses['get_commands'].elapsedMs
            stateModel = $stateModel
            availableModelCount = $models.Count
            fixtureModelFound = $fixtureFound
            extensionLoaded = $true
            extensionName = [string]$probeCommand.name
            extensionSourceRelativeToRuntime = [string]$meta.expectedExtensionRelative
            executableRelativeToRuntime = 'node/node.exe'
            entryRelativeToRuntime = 'pi/dist/bundle/cli.js'
            usesBundledNode = $usesBundledNode
            usesBundledCli = $usesBundledCli
            executablePath = $exePath
            commandLine = $cmdLine
            memoryReady = $readyMemory
            idleSeconds = $thisIdle
            memoryAfterIdle = $null
        }

        if ($thisIdle -gt 0) {
            $idleWatch = [Diagnostics.Stopwatch]::StartNew()
            while ($idleWatch.Elapsed.TotalSeconds -lt $thisIdle) {
                if ($proc.HasExited) { throw ("run {0}: Pi exited during idle wait with code {1}" -f $runIndex, $proc.ExitCode) }
                Start-Sleep -Milliseconds 1000
            }
            if ($proc.HasExited) { throw ("run {0}: Pi exited during idle wait" -f $runIndex) }
            $runResult.memoryAfterIdle = Get-MemorySample $proc.Id
        }

        $descendantIds = @(Get-ProcessTreeIds $proc.Id)
        $shutdownWatch = [Diagnostics.Stopwatch]::StartNew()
        $proc.StandardInput.BaseStream.Close()
        $exited = $proc.WaitForExit(10000)
        $forcedKill = $false
        if (-not $exited) {
            $forcedKill = $true
            & taskkill.exe /PID $proc.Id /T /F | Out-Null
            [void]$proc.WaitForExit(5000)
        }
        $shutdownWatch.Stop()
        $exitCode = if ($proc.HasExited) { $proc.ExitCode } else { $null }
        Start-Sleep -Milliseconds 300
        $lingeringIds = @()
        foreach ($processId in $descendantIds) {
            if (Get-Process -Id $processId -ErrorAction SilentlyContinue) { $lingeringIds += $processId }
        }
        foreach ($processId in $lingeringIds) { Stop-Process -Id $processId -Force -ErrorAction SilentlyContinue }
        $stderrText = ''
        try {
            if ($stderrTask.Wait(3000)) { $stderrText = [string]$stderrTask.Result }
        } catch { $stderrText = '' }
        $stderrBytes = [Text.Encoding]::UTF8.GetByteCount($stderrText)
        $runResult.shutdownMs = [math]::Round($shutdownWatch.Elapsed.TotalMilliseconds, 2)
        $runResult.exitCode = $exitCode
        $runResult.forcedKill = $forcedKill
        $runResult.lingeringProcesses = $lingeringIds.Count
        $runResult.stderrBytes = $stderrBytes
        $runResult.extraStdoutRecords = $extraRecords
        $runResult.stderrPreview = if ($stderrBytes -gt 0) { $stderrText.Substring(0, [math]::Min(400, $stderrText.Length)) } else { '' }
        $runResults += $runResult
        $activeProc = $null
        $activeStderrTask = $null
        Write-Log ("run {0} ok: state={1}ms models={2}ms commands={3}ms shutdown={4}ms exit={5}" -f $runIndex, $runResult.spawnToStateResponseMs, $runResult.spawnToModelsResponseMs, $runResult.spawnToCommandsResponseMs, $runResult.shutdownMs, $exitCode)
        if ($forcedKill -or $exitCode -ne 0 -or $lingeringIds.Count -gt 0) {
            throw ("run {0}: orderly shutdown failed: exit={1} forced={2} lingering={3}" -f $runIndex, $exitCode, $forcedKill, $lingeringIds.Count)
        }
        if ($stderrBytes -ne 0) { throw ("run {0}: unexpected stderr: {1}" -f $runIndex, $runResult.stderrPreview) }
    }

    $report.runs = @($runResults)
    $report.passed = ($runResults.Count -eq $runsRequested)
    if (-not $report.passed) { throw 'not all requested runs completed' }
    Write-Log ("DONE passed={0} runs={1}" -f $report.passed, $runResults.Count)
} catch {
    $caught = $_
    $errText = [string]$caught.Exception.Message
    Write-Diag ("catch: {0}" -f $errText)
    try {
        if ($null -ne $activeStderrTask -and $activeStderrTask.Wait(1500)) {
            $lateErr = [string]$activeStderrTask.Result
            if ($lateErr.Length -gt 0) { $errText += '; activeStderr=' + $lateErr.Substring(0, [math]::Min(500, $lateErr.Length)) }
        }
        if ($null -ne $activeProc) {
            $errText += ('; activeExited=' + [string]$activeProc.HasExited)
            if ($activeProc.HasExited) { $errText += '; activeExit=' + [string]$activeProc.ExitCode }
        }
    } catch { }
    $report.error = $errText
    $report.errorDetail = [string]$caught.Exception.ToString()
    $report.runs = @($runResults)
    $report.passed = $false
    Write-Log ("ERROR: {0}" -f $report.error)
} finally {
    Write-Log 'finally: begin'
    Write-Diag ('report keys: ' + (($report.Keys | ForEach-Object { [string]$_ }) -join ','))
    Write-Diag ('error: ' + ([string]$report.error))
    try { Write-JsonFile $report $reportPath; Write-Log 'finally: report written' } catch { Write-Log ("failed writing report: {0}" -f $_.Exception.Message) }
    try { [IO.File]::WriteAllText($donePath, 'done', [Text.Encoding]::ASCII); Write-Log 'finally: done written' } catch { Write-Log ("failed writing done: {0}" -f $_.Exception.Message) }
    Write-Log 'shutting down sandbox'
    Start-Sleep -Milliseconds 700
    & shutdown.exe /s /t 0 /f | Out-Null
}
