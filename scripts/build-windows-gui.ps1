$ErrorActionPreference = "Stop"
Set-Location (Split-Path -Parent $PSScriptRoot)
New-Item -ItemType Directory -Force -Path "bin" | Out-Null

$env:CGO_ENABLED = "0"
Write-Host "[1/2] Building Desktop GUI binary (zero console window): bin/pi-tavern.exe ..."
go build -trimpath -ldflags="-s -w -H=windowsgui" -o "bin/pi-tavern.exe" ./cmd/pi-tavern

Write-Host "[2/2] Building Headless CLI/Server binary: bin/pi-tavern-server.exe ..."
go build -trimpath -ldflags="-s -w" -o "bin/pi-tavern-server.exe" ./cmd/pi-tavern

Get-ChildItem "bin/*.exe" | Select-Object Name, @{Name="SizeMB";Expression={[math]::Round($_.Length / 1MB, 2)}}
