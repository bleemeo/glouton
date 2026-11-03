// Deferred custom action running a command without a console window, like the WixQuietExec of WiX, which wixl
// doesn't have. A visible console can be closed, which kills the command, or frozen by a click (QuickEdit mode)
// until a key is pressed, which blocks the installation while the custom action waits for the command.
// The output of the command goes to the MSI log.

#include <string.h>
#include <windows.h>
#include <msi.h>
#include <msiquery.h>

// logError writes the message and the Windows error code to the MSI log.
static void logError(MSIHANDLE install, const char *message, DWORD err)
{
    MSIHANDLE record = MsiCreateRecord(2);

    if (record == 0) {
        return;
    }

    MsiRecordSetStringA(record, 0, "QuietExec: [1] (error [2])");
    MsiRecordSetStringA(record, 1, message);
    MsiRecordSetInteger(record, 2, (int)err);
    MsiProcessMessage(install, INSTALLMESSAGE_INFO, record);
    MsiCloseHandle(record);
}

// logLine writes a line of the command output to the MSI log.
static void logLine(MSIHANDLE install, char *line)
{
    size_t len = strlen(line);

    if (len > 0 && line[len - 1] == '\r') {
        line[--len] = 0;
    }

    if (len == 0) {
        return;
    }

    // The command writes in the code page of its console, the OEM one. A byte is at most one character.
    WCHAR wide[4096];

    if (MultiByteToWideChar(CP_OEMCP, 0, line, -1, wide, sizeof(wide) / sizeof(wide[0])) == 0) {
        return;
    }

    MSIHANDLE record = MsiCreateRecord(1);

    if (record == 0) {
        return;
    }

    MsiRecordSetStringA(record, 0, "QuietExec: [1]");
    MsiRecordSetStringW(record, 1, wide);
    MsiProcessMessage(install, INSTALLMESSAGE_INFO, record);
    MsiCloseHandle(record);
}

// logOutput writes the output read from pipe to the MSI log, line by line, until every writer closed it.
// A line longer than the buffer is written in several parts.
static void logOutput(MSIHANDLE install, HANDLE pipe)
{
    char buffer[4096];
    DWORD len = 0;
    DWORD read = 0;

    while (ReadFile(pipe, buffer + len, sizeof(buffer) - 1 - len, &read, NULL) && read > 0) {
        len += read;

        char *start = buffer;
        char *end;

        while ((end = memchr(start, '\n', buffer + len - start)) != NULL) {
            *end = 0;
            logLine(install, start);
            start = end + 1;
        }

        len -= start - buffer;
        memmove(buffer, start, len);

        if (len == sizeof(buffer) - 1) {
            buffer[len] = 0;
            logLine(install, buffer);
            len = 0;
        }
    }

    buffer[len] = 0;
    logLine(install, buffer);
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

// run runs commandLine without a console window, with its output in the MSI log, and waits for it.
static UINT run(MSIHANDLE install, WCHAR *commandLine)
{
    SECURITY_ATTRIBUTES inheritable = { sizeof(inheritable), NULL, TRUE };
    HANDLE readPipe = NULL;
    HANDLE writePipe = NULL;

    if (!CreatePipe(&readPipe, &writePipe, &inheritable, 0)) {
        logError(install, "can't create the output pipe", GetLastError());

        return ERROR_INSTALL_FAILURE;
    }

    // The command reads nothing: its input is NUL, so a read ends at once instead of waiting.
    HANDLE input = CreateFileW(L"NUL", GENERIC_READ, FILE_SHARE_READ | FILE_SHARE_WRITE, &inheritable, OPEN_EXISTING,
        FILE_ATTRIBUTE_NORMAL, NULL);

    if (input == INVALID_HANDLE_VALUE || !SetHandleInformation(readPipe, HANDLE_FLAG_INHERIT, 0)) {
        logError(install, "can't prepare the standard handles", GetLastError());

        if (input != INVALID_HANDLE_VALUE) {
            CloseHandle(input);
        }

        CloseHandle(readPipe);
        CloseHandle(writePipe);

        return ERROR_INSTALL_FAILURE;
    }

    STARTUPINFOW startup = { 0 };
    PROCESS_INFORMATION process = { 0 };

    startup.cb = sizeof(startup);
    startup.dwFlags = STARTF_USESTDHANDLES;
    startup.hStdInput = input;
    startup.hStdOutput = writePipe;
    startup.hStdError = writePipe;

    // CREATE_NO_WINDOW gives the command a console without a window, which the console programs it runs share.
    BOOL started = CreateProcessW(NULL, commandLine, NULL, NULL, TRUE, CREATE_NO_WINDOW, NULL, NULL, &startup,
        &process);
    DWORD err = GetLastError();

    // Only the command keeps the write end, so the read ends when the command exits.
    CloseHandle(input);
    CloseHandle(writePipe);

    if (!started) {
        logError(install, "can't start the command", err);
        CloseHandle(readPipe);

        return ERROR_INSTALL_FAILURE;
    }

    CloseHandle(process.hThread);
    logOutput(install, readPipe);
    CloseHandle(readPipe);

    DWORD exitCode = 0;

    if (WaitForSingleObject(process.hProcess, INFINITE) != WAIT_OBJECT_0 ||
        !GetExitCodeProcess(process.hProcess, &exitCode)) {
        logError(install, "can't get the exit code of the command", GetLastError());
        CloseHandle(process.hProcess);

        return ERROR_INSTALL_FAILURE;
    }

    CloseHandle(process.hProcess);

    if (exitCode != 0) {
        logError(install, "the command failed", exitCode);

        return ERROR_INSTALL_FAILURE;
    }

    return ERROR_SUCCESS;
}

// QuietExec runs the command line given as CustomActionData without a console window.
__declspec(dllexport) UINT __stdcall QuietExec(MSIHANDLE install)
{
    WCHAR *commandLine = getCustomActionData(install);
    if (commandLine == NULL) {
        logError(install, "can't read CustomActionData", GetLastError());

        return ERROR_INSTALL_FAILURE;
    }

    UINT result = run(install, commandLine);

    HeapFree(GetProcessHeap(), 0, commandLine);

    return result;
}
