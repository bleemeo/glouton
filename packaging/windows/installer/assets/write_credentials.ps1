# This script is executed with admin privileges after installing Glouton.
# It writes the credentials read by Glouton. The credentials are only given on new
# installations, not on upgrades.
# Don't use Start-Transcript here: its header contains the command line, so it would
# write the registration key to the logs.
param(
    [string]$AccountId = "",
    [string]$RegistrationKey = ""
)

$credentialsFile = "C:\ProgramData\glouton\conf.d\credentials.xml"

# Keep the existing file when no credentials are given.
if ($AccountId -or $RegistrationKey -or -not (Test-Path $credentialsFile)) {
    $accountIdAttr = [System.Security.SecurityElement]::Escape($AccountId)
    $registrationKeyAttr = [System.Security.SecurityElement]::Escape($RegistrationKey)
    $credentials = "<?xml version=`"1.0`" encoding=`"utf-8`"?>`r`n<credentials account_id=`"$accountIdAttr`" registration_key=`"$registrationKeyAttr`"/>`r`n"

    # WriteAllText writes UTF-8 without BOM.
    [System.IO.File]::WriteAllText($credentialsFile, $credentials)
}
