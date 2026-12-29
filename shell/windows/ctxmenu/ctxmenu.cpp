// NimboCtxMenu.dll — Windows 11 modern context-menu handler for Nimbo.
//
// Implements IExplorerCommand: a top-level "Nimbo" command with sub-commands
// (Share / Version history / Always keep on this device / Free up space / Sync
// this first). Each leaf relaunches the packaged GUI exe with the matching verb
// and the selected path(s) — the same verbs the legacy registry submenu uses.
// The COM server is registered by the MSIX AppxManifest (windows.comServer +
// windows.fileExplorerContextMenus), so this DLL only exposes DllGetClassObject
// / DllCanUnloadNow.
//
// Built with MinGW (w64devkit), statically linked so it has no runtime deps when
// loaded into explorer.exe.

#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <shlobj.h>    // IShellItem
#include <shobjidl.h>  // IShellItemArray, SIGDN, IExplorerCommand
#include <shellapi.h>  // ShellExecuteW
#include <objbase.h>
#include <appmodel.h>  // GetCurrentApplicationUserModelId
#include <stdarg.h>
#include <new>
#include <string>

static HINSTANCE g_hInst = nullptr;
static LONG g_objs = 0;

// --- debug log (%TEMP%\nimbo-ctxmenu.log) ------------------------------------
// Written on every menu open from inside explorer.exe, so it is capped: once
// it passes kMaxLog it starts again from empty (Deck d951).
static const LONGLONG kMaxLog = 256 * 1024;
static void dbg(const wchar_t* msg) {
    wchar_t path[MAX_PATH];
    DWORD n = GetTempPathW(MAX_PATH, path);
    lstrcpynW(path + n, L"nimbo-ctxmenu.log", (int)(MAX_PATH - n));
    HANDLE h = CreateFileW(path, GENERIC_WRITE, FILE_SHARE_READ | FILE_SHARE_WRITE,
                           nullptr, OPEN_ALWAYS, 0, nullptr);
    if (h == INVALID_HANDLE_VALUE) return;
    LARGE_INTEGER size;
    if (GetFileSizeEx(h, &size) && size.QuadPart > kMaxLog) {
        SetEndOfFile(h); // the pointer is still at 0: empties the file
    }
    SetFilePointer(h, 0, nullptr, FILE_END);
    char out[2048];
    int c = WideCharToMultiByte(CP_UTF8, 0, msg, -1, out, sizeof(out) - 2, nullptr, nullptr);
    if (c > 0) {
        out[c - 1] = '\r'; out[c] = '\n';
        DWORD wr;
        WriteFile(h, out, c + 1, &wr, nullptr);
    }
    CloseHandle(h);
}
static void dbgf(const wchar_t* fmt, ...) {
    wchar_t buf[1024];
    va_list ap; va_start(ap, fmt);
    wvsprintfW(buf, fmt, ap);
    va_end(ap);
    dbg(buf);
}

// {7E9C1A20-3B4D-4F8A-A1C2-9D5E0F7B6A11}
static const CLSID CLSID_NimboMenu =
    {0x7e9c1a20, 0x3b4d, 0x4f8a, {0xa1, 0xc2, 0x9d, 0x5e, 0x0f, 0x7b, 0x6a, 0x11}};

// IExplorerCommand / IEnumExplorerCommand / EXPCMDSTATE / EXPCMDFLAGS and their
// IIDs come from <shobjidl.h>. We implement IExplorerCommand below; its vtable
// order is the SDK's, so the order of our overrides doesn't matter.

// CoTaskMem-allocated wide-string copy (Explorer frees the result).
static HRESULT TaskStrDup(const wchar_t* s, LPWSTR* out) {
    size_t n = (lstrlenW(s) + 1) * sizeof(wchar_t);
    *out = (LPWSTR)CoTaskMemAlloc(n);
    if (!*out) return E_OUTOFMEMORY;
    memcpy(*out, s, n);
    return S_OK;
}

struct Leaf { const wchar_t* title; const wchar_t* verb; };
static const Leaf kLeaves[] = {
    {L"Share",                      L"--share"},
    {L"Version history",            L"--versions"},
    {L"Always keep on this device", L"--keep"},
    {L"Free up space",              L"--free"},
    {L"Sync this first",            L"--sync-first"},
};
static const int kLeafCount = 5;
static const int KIND_ROOT = -1;
static const int KIND_VERSIONS = 1; // kLeaves index: files only, folders have none

// --- Is it in a sync folder? --------------------------------------------------

// Finishes one overlapped read or write by the deadline, or cancels it: this
// runs while Explorer builds its menu, so a stuck app must not hold the menu
// up. Returns the bytes moved, 0 on failure.
static DWORD PipeFinish(HANDLE h, OVERLAPPED* ov, BOOL started, ULONGLONG deadline) {
    if (!started && GetLastError() != ERROR_IO_PENDING) return 0;
    ULONGLONG now = GetTickCount64();
    if (WaitForSingleObject(ov->hEvent, deadline > now ? (DWORD)(deadline - now) : 0) != WAIT_OBJECT_0)
        CancelIoEx(h, ov);
    DWORD n = 0;
    return GetOverlappedResult(h, ov, &n, TRUE) ? n : 0; // waits out the cancel, so ov and the buffer are free
}

// Sends req and returns the one-line reply without its newline, or "".
static std::string PipeAsk(HANDLE h, const std::string& req, DWORD ms) {
    ULONGLONG deadline = GetTickCount64() + ms;
    OVERLAPPED ov = {};
    ov.hEvent = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    if (!ov.hEvent) return std::string();
    std::string reply;
    BOOL ok = WriteFile(h, req.data(), (DWORD)req.size(), nullptr, &ov);
    if (PipeFinish(h, &ov, ok, deadline) == req.size()) {
        char buf[64];
        while (reply.size() < sizeof(buf) && reply.find('\n') == std::string::npos) {
            ok = ReadFile(h, buf, sizeof(buf), nullptr, &ov); // resets the event
            DWORD n = PipeFinish(h, &ov, ok, deadline);
            if (n == 0) break;
            reply.append(buf, n);
        }
    }
    CloseHandle(ov.hEvent);
    size_t nl = reply.find('\n');
    return nl == std::string::npos ? std::string() : reply.substr(0, nl);
}

static bool ProcessUserSid(HANDLE proc, BYTE* out, DWORD outLen) {
    HANDLE tok = nullptr;
    if (!OpenProcessToken(proc, TOKEN_QUERY, &tok)) return false;
    alignas(TOKEN_USER) BYTE buf[256];
    DWORD n = 0;
    bool ok = GetTokenInformation(tok, TokenUser, buf, sizeof(buf), &n) &&
              CopySid(outLen, (PSID)out, ((TOKEN_USER*)buf)->User.Sid);
    CloseHandle(tok);
    return ok;
}

// Whether the pipe's server runs as the same Windows user as us. Another user
// on the PC who created the pipe first would otherwise be told which files are
// right-clicked, and could hide the menu. Same check as thumbnail.inc.cpp.
static bool PipeServerIsSameUser(HANDLE pipe) {
    ULONG pid = 0;
    if (!GetNamedPipeServerProcessId(pipe, &pid)) return false;
    HANDLE proc = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, FALSE, pid);
    if (!proc) return false;
    BYTE server[SECURITY_MAX_SID_SIZE], self[SECURITY_MAX_SID_SIZE];
    bool ok = ProcessUserSid(proc, server, sizeof(server)) &&
              ProcessUserSid(GetCurrentProcess(), self, sizeof(self)) &&
              EqualSid((PSID)server, (PSID)self);
    CloseHandle(proc);
    return ok;
}

// SECURITY_IDENTIFICATION: the server may see who we are, not act as us.
static const DWORD kPipeFlags = FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION;

#ifndef STATUS_PIPE // a test build can point this at a stand-in
#define STATUS_PIPE L"\\\\.\\pipe\\Nimbo-overlay"
#endif
static const wchar_t* kPipe = STATUS_PIPE;

// Asks the app over its status pipe whether the path is in a sync folder
// (IS_INSIDE, internal/overlay/protocol.go). Only a clear "no" counts: with
// the app closed, busy or older than the question the menu is shown, as the
// entries can still start the app.
static bool OutsideSyncFolders(const wchar_t* path) {
    HANDLE h = CreateFileW(kPipe, GENERIC_READ | GENERIC_WRITE, 0, nullptr, OPEN_EXISTING, kPipeFlags, nullptr);
    if (h == INVALID_HANDLE_VALUE && GetLastError() == ERROR_PIPE_BUSY && WaitNamedPipeW(kPipe, 100))
        h = CreateFileW(kPipe, GENERIC_READ | GENERIC_WRITE, 0, nullptr, OPEN_EXISTING, kPipeFlags, nullptr);
    if (h == INVALID_HANDLE_VALUE) return false;
    if (!PipeServerIsSameUser(h)) {
        CloseHandle(h);
        return false;
    }

    std::string reply;
    int n = WideCharToMultiByte(CP_UTF8, 0, path, -1, nullptr, 0, nullptr, nullptr);
    if (n > 1) {
        std::string req(n, '\0');
        WideCharToMultiByte(CP_UTF8, 0, path, -1, &req[0], n, nullptr, nullptr);
        req[n - 1] = '\n';
        req.insert(0, "IS_INSIDE:");
        reply = PipeAsk(h, req, 250);
    }
    CloseHandle(h);
    return reply == "INSIDE:NO";
}

// A selection comes from one Explorer window, so its first item speaks for it.
static bool SelectionOutside(IShellItemArray* items) {
    IShellItem* it = nullptr;
    if (!items || FAILED(items->GetItemAt(0, &it)) || !it) return false;
    PWSTR path = nullptr;
    bool outside = false;
    if (SUCCEEDED(it->GetDisplayName(SIGDN_FILESYSPATH, &path)) && path) {
        outside = OutsideSyncFolders(path);
        CoTaskMemFree(path);
    }
    it->Release();
    return outside;
}

// Whether the selection holds a real folder. A zip file is a "folder" to
// Explorer too, but one with a stream.
static bool SelectionHasFolder(IShellItemArray* items) {
    DWORD count = 0;
    if (!items || FAILED(items->GetCount(&count))) return false;
    if (count > 100) count = 100; // no menu is worth walking thousands of items for
    for (DWORD i = 0; i < count; ++i) {
        IShellItem* it = nullptr;
        if (FAILED(items->GetItemAt(i, &it)) || !it) continue;
        SFGAOF attrs = 0;
        HRESULT hr = it->GetAttributes(SFGAO_FOLDER | SFGAO_STREAM, &attrs);
        it->Release();
        if (SUCCEEDED(hr) && (attrs & SFGAO_FOLDER) && !(attrs & SFGAO_STREAM)) return true;
    }
    return false;
}

// Full path to the packaged GUI exe (sits next to this DLL in the package).
static std::wstring ExePath() {
    wchar_t mod[MAX_PATH];
    GetModuleFileNameW(g_hInst, mod, MAX_PATH);
    wchar_t* slash = wcsrchr(mod, L'\\');
    if (slash) *slash = 0;
    return std::wstring(mod) + L"\\nimbo-gui.exe";
}

// AppUserModelId returns this (packaged) process's AUMID, or "" when unpackaged.
static std::wstring AppUserModelId() {
    UINT32 len = 0;
    GetCurrentApplicationUserModelId(&len, nullptr); // sets required length
    if (len == 0) return L"";
    std::wstring s(len, L'\0');
    if (GetCurrentApplicationUserModelId(&len, &s[0]) != 0) return L"";
    if (!s.empty() && s.back() == L'\0') s.pop_back();
    return s;
}

// Launch runs the Nimbo app once per selected item with "<verb> <path>". When
// packaged we MUST activate via the AppUserModelId (ApplicationActivationManager)
// so the launch carries package identity and reaches the running single instance
// — launching the WindowsApps exe by path starts a separate, identity-less copy
// that the verb never reaches. Unpackaged (loose dev exe) falls back to
// ShellExecute.
static void Launch(const wchar_t* verb, IShellItemArray* items) {
    if (!items) { dbg(L"Launch: null items"); return; }
    DWORD count = 0;
    items->GetCount(&count);
    std::wstring aumid = AppUserModelId();
    dbgf(L"Launch verb=%s aumid=%s count=%u", verb, aumid.c_str(), count);

    IApplicationActivationManager* aam = nullptr;
    if (!aumid.empty()) {
        HRESULT hr = CoCreateInstance(CLSID_ApplicationActivationManager, nullptr,
                                      CLSCTX_LOCAL_SERVER, IID_IApplicationActivationManager, (void**)&aam);
        if (FAILED(hr)) { dbgf(L"  CoCreate AAM 0x%08x", hr); aam = nullptr; }
    }
    std::wstring exe = ExePath();

    for (DWORD i = 0; i < count; ++i) {
        IShellItem* it = nullptr;
        if (FAILED(items->GetItemAt(i, &it)) || !it) continue;
        PWSTR path = nullptr;
        if (SUCCEEDED(it->GetDisplayName(SIGDN_FILESYSPATH, &path)) && path) {
            std::wstring args = std::wstring(verb) + L" \"" + path + L"\"";
            if (aam) {
                DWORD pid = 0;
                HRESULT ar = aam->ActivateApplication(aumid.c_str(), args.c_str(), AO_NONE, &pid);
                dbgf(L"  ActivateApplication %s -> 0x%08x pid=%lu", args.c_str(), (unsigned)ar, pid);
            } else {
                HINSTANCE r = ShellExecuteW(nullptr, L"open", exe.c_str(), args.c_str(), nullptr, SW_SHOWNORMAL);
                dbgf(L"  ShellExecute %s -> %p", args.c_str(), (void*)r);
            }
            CoTaskMemFree(path);
        } else {
            dbg(L"  GetDisplayName(FILESYSPATH) failed");
        }
        it->Release();
    }
    if (aam) aam->Release();
}

// --- The command (root or one leaf) ------------------------------------------

class Command : public IExplorerCommand {
public:
    explicit Command(int kind) : m_ref(1), m_kind(kind) { InterlockedIncrement(&g_objs); }
    virtual ~Command() { InterlockedDecrement(&g_objs); }

    // IUnknown
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override {
        if (riid == IID_IUnknown || riid == IID_IExplorerCommand) {
            *ppv = static_cast<IExplorerCommand*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&m_ref); }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG r = InterlockedDecrement(&m_ref);
        if (r == 0) delete this;
        return r;
    }

    // IExplorerCommand
    HRESULT STDMETHODCALLTYPE GetTitle(IShellItemArray*, LPWSTR* ppszName) override {
        const wchar_t* t = (m_kind == KIND_ROOT) ? L"OtherSync" : kLeaves[m_kind].title; // the product name; the Verb Id and CLSID stay Nimbo
        return TaskStrDup(t, ppszName);
    }
    HRESULT STDMETHODCALLTYPE GetIcon(IShellItemArray*, LPWSTR* ppszIcon) override {
        if (m_kind != KIND_ROOT) { *ppszIcon = nullptr; return E_NOTIMPL; }
        std::wstring ico = ExePath() + L",0";
        return TaskStrDup(ico.c_str(), ppszIcon);
    }
    HRESULT STDMETHODCALLTYPE GetToolTip(IShellItemArray*, LPWSTR* ppszInfotip) override {
        *ppszInfotip = nullptr;
        return E_NOTIMPL;
    }
    HRESULT STDMETHODCALLTYPE GetCanonicalName(GUID* pguidCommandName) override {
        *pguidCommandName = GUID_NULL;
        return E_NOTIMPL;
    }
    HRESULT STDMETHODCALLTYPE GetState(IShellItemArray* items, BOOL, EXPCMDSTATE* pCmdState) override {
        bool hide = (m_kind == KIND_ROOT && SelectionOutside(items)) ||
                    (m_kind == KIND_VERSIONS && SelectionHasFolder(items));
        *pCmdState = hide ? ECS_HIDDEN : ECS_ENABLED;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetFlags(EXPCMDFLAGS* pFlags) override {
        *pFlags = (m_kind == KIND_ROOT) ? ECF_HASSUBCOMMANDS : ECF_DEFAULT;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE EnumSubCommands(IEnumExplorerCommand** ppEnum) override;
    HRESULT STDMETHODCALLTYPE Invoke(IShellItemArray* psiItemArray, IBindCtx*) override {
        dbgf(L"Invoke kind=%d", m_kind);
        if (m_kind != KIND_ROOT) Launch(kLeaves[m_kind].verb, psiItemArray);
        return S_OK;
    }

private:
    LONG m_ref;
    int  m_kind;
};

// --- Sub-command enumerator ---------------------------------------------------

class Enum : public IEnumExplorerCommand {
public:
    Enum() : m_ref(1), m_idx(0) { InterlockedIncrement(&g_objs); }
    virtual ~Enum() { InterlockedDecrement(&g_objs); }

    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override {
        if (riid == IID_IUnknown || riid == IID_IEnumExplorerCommand) {
            *ppv = static_cast<IEnumExplorerCommand*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&m_ref); }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG r = InterlockedDecrement(&m_ref);
        if (r == 0) delete this;
        return r;
    }
    HRESULT STDMETHODCALLTYPE Next(ULONG celt, IExplorerCommand** out, ULONG* fetched) override {
        dbgf(L"Enum::Next celt=%lu idx=%d", celt, m_idx);
        ULONG got = 0;
        for (; got < celt && m_idx < kLeafCount; ++got, ++m_idx) {
            Command* c = new (std::nothrow) Command(m_idx);
            if (!c) break;
            out[got] = c; // ref count 1, ownership transferred
        }
        if (fetched) *fetched = got;
        return (got == celt) ? S_OK : S_FALSE;
    }
    HRESULT STDMETHODCALLTYPE Skip(ULONG celt) override { m_idx += (int)celt; return S_OK; }
    HRESULT STDMETHODCALLTYPE Reset() override { m_idx = 0; return S_OK; }
    HRESULT STDMETHODCALLTYPE Clone(IEnumExplorerCommand** ppEnum) override {
        *ppEnum = nullptr;
        return E_NOTIMPL;
    }

private:
    LONG m_ref;
    int  m_idx;
};

HRESULT STDMETHODCALLTYPE Command::EnumSubCommands(IEnumExplorerCommand** ppEnum) {
    dbgf(L"EnumSubCommands kind=%d", m_kind);
    *ppEnum = nullptr;
    if (m_kind != KIND_ROOT) return E_NOTIMPL;
    Enum* e = new (std::nothrow) Enum();
    if (!e) return E_OUTOFMEMORY;
    *ppEnum = e;
    return S_OK;
}

// --- Class factory ------------------------------------------------------------

class Factory : public IClassFactory {
public:
    Factory() : m_ref(1) {}
    virtual ~Factory() = default; // Release deletes through this type
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override {
        if (riid == IID_IUnknown || riid == IID_IClassFactory) {
            *ppv = static_cast<IClassFactory*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&m_ref); }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG r = InterlockedDecrement(&m_ref);
        if (r == 0) delete this;
        return r;
    }
    HRESULT STDMETHODCALLTYPE CreateInstance(IUnknown* outer, REFIID riid, void** ppv) override {
        if (outer) return CLASS_E_NOAGGREGATION;
        Command* c = new (std::nothrow) Command(KIND_ROOT);
        if (!c) return E_OUTOFMEMORY;
        HRESULT hr = c->QueryInterface(riid, ppv);
        c->Release();
        return hr;
    }
    HRESULT STDMETHODCALLTYPE LockServer(BOOL) override { return S_OK; }

private:
    LONG m_ref;
};

// --- DLL exports --------------------------------------------------------------

extern "C" HRESULT STDMETHODCALLTYPE DllGetClassObject(REFCLSID rclsid, REFIID riid, void** ppv) {
    if (rclsid == CLSID_NimboMenu) {
        Factory* f = new (std::nothrow) Factory();
        if (!f) return E_OUTOFMEMORY;
        HRESULT hr = f->QueryInterface(riid, ppv);
        f->Release();
        return hr;
    }
    return CLASS_E_CLASSNOTAVAILABLE;
}

extern "C" HRESULT STDMETHODCALLTYPE DllCanUnloadNow() {
    return (g_objs == 0) ? S_OK : S_FALSE;
}

BOOL WINAPI DllMain(HINSTANCE hInst, DWORD reason, LPVOID) {
    if (reason == DLL_PROCESS_ATTACH) {
        g_hInst = hInst;
        DisableThreadLibraryCalls(hInst);
    }
    return TRUE;
}
