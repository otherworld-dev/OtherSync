# Writes the "releases" file a partner build's in-app updater reads, for hosting
# as plain static files (no GitHub repo, no server code).
#
# The app asks <apiBase>/releases?per_page=30 and expects GitHub's list of
# releases (internal/update). A static host ignores the query, so a file named
# "releases" beside the .msix answers it: set the partner's apiBase to the same
# address as feedBaseUrl. Only the newest version matters to the app, so the
# file lists just this one.
#
# Upload the .msix first and this file last: once "releases" names a version,
# installed copies start downloading it.
param(
    [Parameter(Mandatory = $true)][string]$Version,       # X.Y.Z.N, the version the MSIX really has
    [Parameter(Mandatory = $true)][string]$BaseUrl,       # where the files are hosted (partner.json feedBaseUrl)
    [Parameter(Mandatory = $true)][string]$MsixPath,      # the built package; its file name is the download name
    [Parameter(Mandatory = $true)][string]$DisplayName,
    [Parameter(Mandatory = $true)][string]$OutDir,
    [string]$NotesFile = ""                               # shown in the app's update prompt; empty = none
)
$ErrorActionPreference = "Stop"
if ($Version -notmatch '^\d+\.\d+\.\d+\.\d+$') { throw "-Version '$Version' must be X.Y.Z.N" }
if ($BaseUrl -notmatch '^https://[^/\s]+') { throw "-BaseUrl '$BaseUrl' must be an https:// address" }
$base = $BaseUrl.TrimEnd('/')
$msix = Get-Item -LiteralPath $MsixPath
$url = "$base/" + [uri]::EscapeDataString($msix.Name)
# The same characters as checkUpdateURL in restart_windows.go: the installed app
# refuses an update whose address has any other.
if ($url -cnotmatch '^https://[A-Za-z0-9\-._~:/?#\[\]&+,;=%]+$') {
    throw "the download address '$url' has characters the app refuses. Use a -BaseUrl of plain letters, digits and - . _ (or percent-encode the rest)."
}
$notes = ""
if ($NotesFile) { $notes = [System.IO.File]::ReadAllText((Resolve-Path -LiteralPath $NotesFile)) }

$release = [ordered]@{
    tag_name     = "v$Version"
    name         = "$DisplayName $Version"
    html_url     = "$base/"
    body         = $notes
    draft        = $false
    prerelease   = $false
    published_at = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    assets       = @([ordered]@{
        name                 = $msix.Name
        browser_download_url = $url
        size                 = $msix.Length
    })
}
# -InputObject keeps the outer list: piped, a list of one becomes a bare object.
# No BOM: the app's JSON reader refuses one.
$json = ConvertTo-Json -InputObject @($release) -Depth 5
$out = Join-Path $OutDir "releases"
[System.IO.File]::WriteAllText($out, $json, (New-Object System.Text.UTF8Encoding($false)))
Write-Host "Wrote $out (v$Version, $($msix.Name))"
