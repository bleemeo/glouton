// Deferred custom actions writing the credentials read by Glouton (see readXMLCredentials in agent/agent.go).
// They run inside the installer, so the registration key never appears on a process command line.
// They're native code because antivirus software may block script custom actions.
// The credentials are only given on new installations, not on upgrades.
//
// WriteCredentials keeps what a rollback needs next to credentials.xml: a copy of the previous file
// (credentials.xml.rollback) or, when there was none, an empty credentials.xml.created marker.
// WriteCredentialsRollback restores the previous state from them and WriteCredentialsCommit deletes them.
// Glouton only reads the .conf files of conf.d, so these files are never read as configuration.

#include <stdio.h>
#include <string.h>
#include <wchar.h>
#include <windows.h>
#include <msi.h>
#include <msiquery.h>
#include <strsafe.h>

// credentialsPaths are the files of WriteCredentials in the conf.d folder.
struct credentialsPaths {
    WCHAR file[MAX_PATH];
    WCHAR backup[MAX_PATH];
    WCHAR created[MAX_PATH];
};

// logError writes the message and the Windows error code to the MSI log.
static void logError(MSIHANDLE install, const char *message, DWORD err)
{
    MSIHANDLE record = MsiCreateRecord(2);

    if (record == 0) {
        return;
    }

    MsiRecordSetStringA(record, 0, "WriteCredentials: [1] (error [2])");
    MsiRecordSetStringA(record, 1, message);
    MsiRecordSetInteger(record, 2, (int)err);
    MsiProcessMessage(install, INSTALLMESSAGE_INFO, record);
    MsiCloseHandle(record);
}

// getCustomActionData returns the CustomActionData property, to free with HeapFree.
static WCHAR *getCustomActionData(MSIHANDLE install)
{
    WCHAR empty[1] = L"";
    DWORD size = 0;
    UINT err = MsiGetPropertyW(install, L"CustomActionData", empty, &size);

    if (err != ERROR_SUCCESS && err != ERROR_MORE_DATA) {
        SetLastError(err);

        return NULL;
    }

    // The size doesn't count the terminating null character.
    size++;

    WCHAR *data = HeapAlloc(GetProcessHeap(), 0, size * sizeof(WCHAR));
    if (data == NULL) {
        SetLastError(ERROR_OUTOFMEMORY);

        return NULL;
    }

    err = MsiGetPropertyW(install, L"CustomActionData", data, &size);
    if (err != ERROR_SUCCESS) {
        HeapFree(GetProcessHeap(), 0, data);
        SetLastError(err);

        return NULL;
    }

    return data;
}

// getPaths fills paths with the files in the conf.d folder dir, which ends with a backslash.
static BOOL getPaths(MSIHANDLE install, const WCHAR *dir, struct credentialsPaths *paths)
{
    size_t dirLen = wcslen(dir);

    if (dirLen == 0 || dir[dirLen - 1] != L'\\' ||
        FAILED(StringCchPrintfW(paths->file, MAX_PATH, L"%lscredentials.xml", dir)) ||
        FAILED(StringCchPrintfW(paths->backup, MAX_PATH, L"%ls.rollback", paths->file)) ||
        FAILED(StringCchPrintfW(paths->created, MAX_PATH, L"%ls.created", paths->file))) {
        logError(install, "invalid conf.d folder in CustomActionData", ERROR_INVALID_DATA);

        return FALSE;
    }

    return TRUE;
}

static BOOL fileExists(const WCHAR *path)
{
    return GetFileAttributesW(path) != INVALID_FILE_ATTRIBUTES;
}

// deleteFile deletes the file at path, a missing file is not an error.
static BOOL deleteFile(const WCHAR *path)
{
    return DeleteFileW(path) || GetLastError() == ERROR_FILE_NOT_FOUND;
}

// deleteRollbackFiles deletes credentials.xml.rollback and credentials.xml.created.
static BOOL deleteRollbackFiles(MSIHANDLE install, const struct credentialsPaths *paths)
{
    if (!deleteFile(paths->backup) || !deleteFile(paths->created)) {
        logError(install, "can't delete the rollback files of credentials.xml", GetLastError());

        return FALSE;
    }

    return TRUE;
}

// appendLiteral appends s to out and returns the end of out.
static char *appendLiteral(char *out, const char *s)
{
    size_t len = strlen(s);

    memcpy(out, s, len);

    return out + len;
}

// appendEscaped appends s to out, with the XML special characters and everything outside printable ASCII
// written as character references, so the file is plain ASCII (valid UTF-8) whatever the input.
// The characters XML doesn't allow, like control characters, are replaced by U+FFFD so the file stays valid.
// It returns the end of out, which needs room for 10 characters per character of s ("&#1114111;").
static char *appendEscaped(char *out, const WCHAR *s)
{
    for (; *s != 0; s++) {
        unsigned long c = *s;

        // The terminating null character is never a low surrogate.
        if (c >= 0xd800 && c <= 0xdbff && s[1] >= 0xdc00 && s[1] <= 0xdfff) {
            c = 0x10000 + ((c - 0xd800) << 10) + (s[1] - 0xdc00);
            s++;
        }

        if ((c < 0x20 && c != '\t' && c != '\n' && c != '\r') || (c >= 0xd800 && c <= 0xdfff) || c == 0xfffe || c == 0xffff) {
            c = 0xfffd;
        }

        if (c >= 0x20 && c <= 0x7e && strchr("&<>\"'", (int)c) == NULL) {
            *out++ = (char)c;
        } else {
            out += sprintf(out, "&#%lu;", c);
        }
    }

    return out;
}

// writeFile replaces the content of the file at path.
static BOOL writeFile(const WCHAR *path, const char *content, DWORD len)
{
    HANDLE file = CreateFileW(path, GENERIC_WRITE, 0, NULL, CREATE_ALWAYS, FILE_ATTRIBUTE_NORMAL, NULL);
    if (file == INVALID_HANDLE_VALUE) {
        return FALSE;
    }

    DWORD written = 0;
    BOOL ok = WriteFile(file, content, len, &written, NULL) && written == len;
    DWORD err = GetLastError();

    if (!CloseHandle(file) && ok) {
        return FALSE;
    }

    SetLastError(err);

    return ok;
}

// writeCredentials writes credentials.xml, after keeping what a rollback needs.
static UINT writeCredentials(MSIHANDLE install, const struct credentialsPaths *paths, const WCHAR *accountId,
    const WCHAR *registrationKey)
{
    static const char header[] = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\r\n<credentials account_id=\"";
    static const char middle[] = "\" registration_key=\"";
    static const char footer[] = "\"/>\r\n";

    // Leftovers of an interrupted installation would be restored by a rollback.
    if (!deleteRollbackFiles(install, paths)) {
        return ERROR_INSTALL_FAILURE;
    }

    BOOL exists = fileExists(paths->file);

    // Keep the existing file when no credentials are given.
    if (*accountId == 0 && *registrationKey == 0 && exists) {
        return ERROR_SUCCESS;
    }

    if (exists && !CopyFileW(paths->file, paths->backup, FALSE)) {
        logError(install, "can't copy credentials.xml to credentials.xml.rollback", GetLastError());

        return ERROR_INSTALL_FAILURE;
    }

    if (!exists && !writeFile(paths->created, "", 0)) {
        logError(install, "can't create credentials.xml.created", GetLastError());

        return ERROR_INSTALL_FAILURE;
    }

    size_t contentSize = sizeof(header) + sizeof(middle) + sizeof(footer) +
        (wcslen(accountId) + wcslen(registrationKey)) * 10;
    char *content = HeapAlloc(GetProcessHeap(), 0, contentSize);

    if (content == NULL) {
        logError(install, "can't allocate the file content", ERROR_OUTOFMEMORY);

        return ERROR_INSTALL_FAILURE;
    }

    char *end = appendLiteral(content, header);

    end = appendEscaped(end, accountId);
    end = appendLiteral(end, middle);
    end = appendEscaped(end, registrationKey);
    end = appendLiteral(end, footer);

    UINT result = ERROR_SUCCESS;

    if (!writeFile(paths->file, content, (DWORD)(end - content))) {
        logError(install, "can't write credentials.xml", GetLastError());
        result = ERROR_INSTALL_FAILURE;
    }

    // Don't leave the registration key in the memory of the custom action server.
    SecureZeroMemory(content, contentSize);
    HeapFree(GetProcessHeap(), 0, content);

    return result;
}

// WriteCredentials writes credentials.xml. Its CustomActionData is
// "<conf.d folder>|<account ID>;<registration key>" ('|' can't be in a path), see WriteCredentials in product.wxs.
__declspec(dllexport) UINT __stdcall WriteCredentials(MSIHANDLE install)
{
    WCHAR *data = getCustomActionData(install);
    if (data == NULL) {
        logError(install, "can't read CustomActionData", GetLastError());

        return ERROR_INSTALL_FAILURE;
    }

    size_t dataLen = wcslen(data);
    WCHAR *accountId = wcschr(data, L'|');
    WCHAR *registrationKey = accountId != NULL ? wcschr(accountId, L';') : NULL;
    struct credentialsPaths paths;
    UINT result = ERROR_INSTALL_FAILURE;

    if (registrationKey == NULL) {
        logError(install, "invalid CustomActionData", ERROR_INVALID_DATA);
    } else {
        // Split the CustomActionData into the folder, the account ID and the registration key.
        *accountId++ = 0;
        *registrationKey++ = 0;

        if (getPaths(install, data, &paths)) {
            result = writeCredentials(install, &paths, accountId, registrationKey);
        }
    }

    SecureZeroMemory(data, dataLen * sizeof(WCHAR));
    HeapFree(GetProcessHeap(), 0, data);

    return result;
}

// runWithPaths runs action with the paths of the conf.d folder given as CustomActionData.
// It never fails: neither a rollback nor leftover rollback files should fail the installation.
static UINT runWithPaths(MSIHANDLE install, void (*action)(MSIHANDLE install, const struct credentialsPaths *paths))
{
    WCHAR *data = getCustomActionData(install);
    if (data == NULL) {
        logError(install, "can't read CustomActionData", GetLastError());

        return ERROR_SUCCESS;
    }

    struct credentialsPaths paths;

    if (getPaths(install, data, &paths)) {
        action(install, &paths);
    }

    HeapFree(GetProcessHeap(), 0, data);

    return ERROR_SUCCESS;
}

static void restoreCredentials(MSIHANDLE install, const struct credentialsPaths *paths)
{
    if (fileExists(paths->backup)) {
        if (!MoveFileExW(paths->backup, paths->file, MOVEFILE_REPLACE_EXISTING)) {
            logError(install, "can't restore credentials.xml from credentials.xml.rollback", GetLastError());
        }
    } else if (fileExists(paths->created)) {
        if (!deleteFile(paths->file)) {
            logError(install, "can't delete credentials.xml", GetLastError());
        }

        deleteRollbackFiles(install, paths);
    }
}

static void commitCredentials(MSIHANDLE install, const struct credentialsPaths *paths)
{
    deleteRollbackFiles(install, paths);
}

// WriteCredentialsRollback restores credentials.xml as it was before WriteCredentials.
// Its CustomActionData is "<conf.d folder>".
__declspec(dllexport) UINT __stdcall WriteCredentialsRollback(MSIHANDLE install)
{
    return runWithPaths(install, restoreCredentials);
}

// WriteCredentialsCommit deletes the files kept for a rollback once the installation succeeded.
// Its CustomActionData is "<conf.d folder>".
__declspec(dllexport) UINT __stdcall WriteCredentialsCommit(MSIHANDLE install)
{
    return runWithPaths(install, commitCredentials);
}
