# Example failure command of metis-automation: posts one message to a webhook.
#
# Copy it next to automation.toml and add:
#
#   [on_failure]
#   command = ["powershell", "-ExecutionPolicy", "Bypass", "-File", "notify.ps1"]
#
# The address of the webhook is often a secret. So it is not in this file, but in
# the environment variable NOTIFY_URL of the account that runs metis-automation.
# The body {"text": "..."} is the one of Slack; change it for another service.

# Without this, a failed request would still end with exit code 0.
$ErrorActionPreference = "Stop"

if (-not $env:NOTIFY_URL) {
    Write-Output "NOTIFY_URL is not set"
    exit 1
}

$lines = @(
    "metis: task $env:METIS_TASK of $env:METIS_WORKSPACE $env:METIS_RESULT",
    "Planned: $env:METIS_PLANNED, attempt $env:METIS_ATTEMPT"
)
# It is empty when metis run did not get as far as its log.
if ($env:METIS_LOG) {
    $lines += "Log on ${env:COMPUTERNAME}: $env:METIS_LOG"
}
$body = @{ text = $lines -join "`n" } | ConvertTo-Json

# Windows PowerShell 5.1 on an older server does not offer TLS 1.2 by itself.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
# As bytes, because Windows PowerShell 5.1 would not send the text as UTF-8.
$bytes = [Text.Encoding]::UTF8.GetBytes($body)
try {
    $null = Invoke-RestMethod -Uri $env:NOTIFY_URL -Method Post -Body $bytes -ContentType "application/json; charset=utf-8" -TimeoutSec 30
} catch {
    # metis-automation shows the last line of the output in its warning.
    Write-Output "message not sent: $($_.Exception.Message)"
    exit 1
}
