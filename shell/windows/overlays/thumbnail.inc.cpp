// thumbnail.inc.cpp — included by overlays.cpp. NOT a standalone TU.
//
// Cloud-files ThumbnailProviderHandler behind CLSID ...0102 (the manifest's
// ThumbnailProviderHandler). GitHub #42.
//
// Inside a cloud sync root Explorer asks THIS handler for every file's
// thumbnail, downloaded or not, instead of the file type's own thumbnailer.
// Until 0.5.0 the class was a null handler that declined every interface, and
// measured on the test VM (2026-12-20, Windows 11, on-demand mode) that made
// IShellItemImageFactory fail with WTS_E_FAILEDEXTRACTION for BOTH a hydrated
// and a dehydrated JPEG, while the same file outside the root thumbnailed fine:
// no thumbnails at all in an on-demand folder.
//
// So:
//  - a file whose content is on disk is handed to the file type's own
//    registered thumbnail handler, exactly what Explorer would have used
//    outside the sync root;
//  - an online-only file (or one whose type has no local thumbnailer) gets the
//    server's preview, fetched by the app over the overlay pipe
//    (RETRIEVE_THUMBNAIL, internal/overlay/protocol.go) and decoded with WIC.
//    Reading the file itself would download it, which a thumbnail must never do.
// Anything that fails returns E_FAIL and Explorer shows the type's icon, which
// is what it showed before.

#include <thumbcache.h>
#include <propsys.h>
#include <wincodec.h>
#include <shlwapi.h>

// MinGW declares IID_IThumbnailProvider but no import library defines it.
static const IID IID_ThumbProvider = {0xe357fccd,0xa995,0x4576,{0xb0,0x1f,0x23,0x46,0x30,0x15,0x4e,0x96}};
#define IID_IThumbnailProvider IID_ThumbProvider

// {E357FCCD-A995-4576-B01F-234630154E96} IThumbnailProvider, as the ShellEx key.
static const wchar_t* kThumbShellEx = L"{e357fccd-a995-4576-b01f-234630154e96}";

#ifndef FILE_ATTRIBUTE_RECALL_ON_OPEN
#define FILE_ATTRIBUTE_RECALL_ON_OPEN 0x00040000
#endif
#ifndef FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS
#define FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS 0x00400000
#endif

// --- Opt-in debug log ------------------------------------------------------------
// Written only when %TEMP%\othersync-thumbs.log already exists (create it to
// switch logging on); never otherwise, so normal installs touch no files.
static void ThumbLog(const wchar_t* fmt, ...) {
    wchar_t path[MAX_PATH];
    DWORD n = GetTempPathW(MAX_PATH, path);
    if (n == 0 || n > MAX_PATH - 32) return;
    lstrcatW(path, L"othersync-thumbs.log");
    HANDLE h = CreateFileW(path, FILE_APPEND_DATA, FILE_SHARE_READ | FILE_SHARE_WRITE, nullptr,
                           OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, nullptr);
    if (h == INVALID_HANDLE_VALUE) return;
    // Prefix the host process, so the log shows where Explorer runs us.
    wchar_t exe[MAX_PATH] = L"?";
    GetModuleFileNameW(nullptr, exe, MAX_PATH);
    wchar_t line[1024];
    int pre = wsprintfW(line, L"%s[%lu] ", PathFindFileNameW(exe), GetCurrentProcessId());
    va_list ap;
    va_start(ap, fmt);
    int len = _vsnwprintf(line + pre, 1020 - pre, fmt, ap);
    if (len >= 0) len += pre;
    va_end(ap);
    if (len < 0) len = 1019;
    line[len] = L'\n';
    line[len + 1] = 0;
    std::string u = Narrow(line);
    DWORD wrote = 0;
    WriteFile(h, u.data(), (DWORD)u.size(), &wrote, nullptr);
    CloseHandle(h);
}

// --- Server preview over the pipe ------------------------------------------------

// Reads exactly n bytes, giving up at the deadline (the app answers within its
// own 20 s budget; this only guards against a hung app).
static bool PipeReadExact(HANDLE h, char* dst, DWORD n, ULONGLONG deadline) {
    DWORD got = 0;
    while (got < n) {
        DWORD avail = 0;
        if (!PeekNamedPipe(h, nullptr, 0, nullptr, &avail, nullptr)) return false;
        if (avail == 0) {
            if (GetTickCount64() > deadline) return false;
            Sleep(15);
            continue;
        }
        DWORD want = n - got, rd = 0;
        if (want > avail) want = avail;
        if (!ReadFile(h, dst + got, want, &rd, nullptr) || rd == 0) return false;
        got += rd;
    }
    return true;
}

// The user a process runs as, copied into out (big enough for any SID).
static bool ProcessUserSid(HANDLE process, BYTE* out, DWORD outLen) {
    HANDLE tok = nullptr;
    if (!OpenProcessToken(process, TOKEN_QUERY, &tok)) return false;
    BYTE buf[256];
    DWORD n = 0;
    bool ok = GetTokenInformation(tok, TokenUser, buf, sizeof(buf), &n) &&
              CopySid(outLen, (PSID)out, ((TOKEN_USER*)buf)->User.Sid);
    CloseHandle(tok);
    return ok;
}

// The image bytes get decoded in this process, so they are only taken from a
// pipe server running as the same user as us: another user on the PC who
// created the pipe first would otherwise be feeding images into Explorer.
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

// Asks the app for the server preview of path at most px per side. Empty =
// none (app not running, file not previewable, server unreachable).
static std::string QueryThumbnail(const wchar_t* path, UINT px) {
    HANDLE h = INVALID_HANDLE_VALUE;
    for (int attempt = 0; attempt < 3; ++attempt) {
        h = CreateFileW(kPipe, GENERIC_READ | GENERIC_WRITE, 0, nullptr, OPEN_EXISTING, 0, nullptr);
        if (h != INVALID_HANDLE_VALUE) break;
        if (GetLastError() != ERROR_PIPE_BUSY) return std::string();
        if (!WaitNamedPipeW(kPipe, 500)) return std::string();
    }
    if (h == INVALID_HANDLE_VALUE) return std::string();
    if (!PipeServerIsSameUser(h)) {
        ThumbLog(L"server: pipe owner is not this user, ignored");
        CloseHandle(h);
        return std::string();
    }

    char num[16];
    wsprintfA(num, "%u", px);
    std::string req = std::string("RETRIEVE_THUMBNAIL:") + num + ":" + Narrow(path) + "\n";
    DWORD wrote = 0;
    if (!WriteFile(h, req.data(), (DWORD)req.size(), &wrote, nullptr)) {
        CloseHandle(h);
        return std::string();
    }

    ULONGLONG deadline = GetTickCount64() + 30000;
    // Header: "THUMBNAIL:<n>\n", read a byte at a time so none of the body is consumed.
    std::string hdr;
    char c;
    while (hdr.size() < 32) {
        if (!PipeReadExact(h, &c, 1, deadline)) { CloseHandle(h); return std::string(); }
        if (c == '\n') break;
        hdr.push_back(c);
    }
    std::string body;
    if (hdr.compare(0, 10, "THUMBNAIL:") == 0) {
        unsigned long n = strtoul(hdr.c_str() + 10, nullptr, 10);
        if (n > 0 && n <= (8u << 20)) {
            body.resize(n);
            if (!PipeReadExact(h, &body[0], (DWORD)n, deadline)) body.clear();
        }
    }
    CloseHandle(h);
    return body;
}

// Decodes PNG/JPEG bytes into a top-down 32-bit DIB no larger than cx on its
// longest side.
static HRESULT DecodeToBitmap(const std::string& bytes, UINT cx, HBITMAP* phbmp) {
    IWICImagingFactory* factory = nullptr;
    HRESULT hr = CoCreateInstance(CLSID_WICImagingFactory, nullptr, CLSCTX_INPROC_SERVER,
                                  IID_IWICImagingFactory, (void**)&factory);
    if (FAILED(hr)) return hr;
    IStream* stream = SHCreateMemStream((const BYTE*)bytes.data(), (UINT)bytes.size());
    IWICBitmapDecoder* dec = nullptr;
    IWICBitmapFrameDecode* frame = nullptr;
    IWICFormatConverter* conv = nullptr;
    IWICBitmapScaler* scaler = nullptr;
    IWICBitmapSource* src = nullptr;
    UINT w = 0, ht = 0;
    hr = stream ? S_OK : E_OUTOFMEMORY;
    if (SUCCEEDED(hr)) hr = factory->CreateDecoderFromStream(stream, nullptr, WICDecodeMetadataCacheOnDemand, &dec);
    if (SUCCEEDED(hr)) hr = dec->GetFrame(0, &frame);
    if (SUCCEEDED(hr)) hr = factory->CreateFormatConverter(&conv);
    if (SUCCEEDED(hr)) hr = conv->Initialize(frame, GUID_WICPixelFormat32bppBGRA, WICBitmapDitherTypeNone,
                                             nullptr, 0.0, WICBitmapPaletteTypeCustom);
    if (SUCCEEDED(hr)) hr = conv->GetSize(&w, &ht);
    if (SUCCEEDED(hr) && (w == 0 || ht == 0)) hr = E_FAIL;
    if (SUCCEEDED(hr)) {
        src = conv;
        src->AddRef();
        UINT longest = w > ht ? w : ht;
        if (cx > 0 && longest > cx) {
            UINT nw = (UINT)((unsigned long long)w * cx / longest), nh = (UINT)((unsigned long long)ht * cx / longest);
            if (nw == 0) nw = 1;
            if (nh == 0) nh = 1;
            if (SUCCEEDED(factory->CreateBitmapScaler(&scaler)) &&
                SUCCEEDED(scaler->Initialize(conv, nw, nh, WICBitmapInterpolationModeFant))) {
                src->Release();
                src = scaler;
                src->AddRef();
                w = nw;
                ht = nh;
            }
        }
    }
    if (SUCCEEDED(hr)) {
        BITMAPINFO bi = {};
        bi.bmiHeader.biSize = sizeof(bi.bmiHeader);
        bi.bmiHeader.biWidth = (LONG)w;
        bi.bmiHeader.biHeight = -(LONG)ht; // top-down
        bi.bmiHeader.biPlanes = 1;
        bi.bmiHeader.biBitCount = 32;
        bi.bmiHeader.biCompression = BI_RGB;
        void* bits = nullptr;
        HBITMAP hb = CreateDIBSection(nullptr, &bi, DIB_RGB_COLORS, &bits, nullptr, 0);
        if (!hb) {
            hr = E_OUTOFMEMORY;
        } else {
            hr = src->CopyPixels(nullptr, w * 4, w * ht * 4, (BYTE*)bits);
            if (SUCCEEDED(hr)) *phbmp = hb;
            else DeleteObject(hb);
        }
    }
    if (src) src->Release();
    if (scaler) scaler->Release();
    if (conv) conv->Release();
    if (frame) frame->Release();
    if (dec) dec->Release();
    if (stream) stream->Release();
    factory->Release();
    return hr;
}

// --- The file type's own thumbnailer for a downloaded file ------------------------

static bool ReadClsidValue(HKEY root, const std::wstring& sub, CLSID* out) {
    wchar_t buf[64];
    DWORD cb = sizeof(buf);
    if (RegGetValueW(root, sub.c_str(), nullptr, RRF_RT_REG_SZ, nullptr, buf, &cb) != ERROR_SUCCESS) return false;
    return SUCCEEDED(CLSIDFromString(buf, out));
}

// The thumbnail handler Explorer would use for ext outside a sync root, in
// the order the shell's association array consults them.
static bool FindTypeThumbnailer(const wchar_t* ext, CLSID* out) {
    wchar_t buf[64];
    DWORD n = 64;
    if (SUCCEEDED(AssocQueryStringW(ASSOCF_INIT_DEFAULTTOSTAR, ASSOCSTR_SHELLEXTENSION, ext, kThumbShellEx, buf, &n)) &&
        SUCCEEDED(CLSIDFromString(buf, out)))
        return true;
    std::wstring shellex = std::wstring(L"\\ShellEx\\") + kThumbShellEx;
    if (ReadClsidValue(HKEY_CLASSES_ROOT, std::wstring(ext) + shellex, out)) return true;
    if (ReadClsidValue(HKEY_CLASSES_ROOT, std::wstring(L"SystemFileAssociations\\") + ext + shellex, out)) return true;
    wchar_t progid[256];
    DWORD cb = sizeof(progid);
    if (RegGetValueW(HKEY_CLASSES_ROOT, ext, nullptr, RRF_RT_REG_SZ, nullptr, progid, &cb) == ERROR_SUCCESS &&
        ReadClsidValue(HKEY_CLASSES_ROOT, std::wstring(progid) + shellex, out))
        return true;
    wchar_t perceived[64];
    cb = sizeof(perceived);
    if (RegGetValueW(HKEY_CLASSES_ROOT, ext, L"PerceivedType", RRF_RT_REG_SZ, nullptr, perceived, &cb) == ERROR_SUCCESS &&
        ReadClsidValue(HKEY_CLASSES_ROOT, std::wstring(L"SystemFileAssociations\\") + perceived + shellex, out))
        return true;
    return false;
}

static bool IsOurClsid(const CLSID& c) {
    // Our whole range {4F8B2C10-1A3D-4E55-9B21-0C7E5A9Dxxxx}: never recurse into ourselves.
    return memcmp(&c, &CLSID_NullThumbnail, sizeof(CLSID) - 2) == 0;
}

static HRESULT LocalThumbnail(const wchar_t* path, UINT cx, HBITMAP* phbmp, WTS_ALPHATYPE* alpha) {
    CLSID clsid;
    const wchar_t* ext = PathFindExtensionW(path);
    if (!ext || !*ext || !FindTypeThumbnailer(ext, &clsid) || IsOurClsid(clsid)) return E_FAIL;
    IThumbnailProvider* tp = nullptr;
    HRESULT hr = CoCreateInstance(clsid, nullptr, CLSCTX_INPROC_SERVER, IID_IThumbnailProvider, (void**)&tp);
    if (FAILED(hr)) {
        ThumbLog(L"local: CoCreateInstance 0x%08X %s", (unsigned)hr, path);
        return hr;
    }
    bool inited = false;
    IInitializeWithStream* iws = nullptr;
    if (SUCCEEDED(tp->QueryInterface(IID_IInitializeWithStream, (void**)&iws))) {
        IStream* st = nullptr;
        if (SUCCEEDED(SHCreateStreamOnFileEx(path, STGM_READ | STGM_SHARE_DENY_NONE, FILE_ATTRIBUTE_NORMAL, FALSE,
                                             nullptr, &st))) {
            inited = SUCCEEDED(iws->Initialize(st, STGM_READ));
            st->Release();
        }
        iws->Release();
    }
    if (!inited) {
        IInitializeWithFile* iwf = nullptr;
        if (SUCCEEDED(tp->QueryInterface(IID_IInitializeWithFile, (void**)&iwf))) {
            inited = SUCCEEDED(iwf->Initialize(path, STGM_READ));
            iwf->Release();
        }
    }
    if (!inited) {
        IInitializeWithItem* iwi = nullptr;
        if (SUCCEEDED(tp->QueryInterface(IID_IInitializeWithItem, (void**)&iwi))) {
            IShellItem* item = nullptr;
            if (SUCCEEDED(SHCreateItemFromParsingName(path, nullptr, IID_IShellItem, (void**)&item))) {
                inited = SUCCEEDED(iwi->Initialize(item, STGM_READ));
                item->Release();
            }
            iwi->Release();
        }
    }
    hr = inited ? tp->GetThumbnail(cx, phbmp, alpha) : E_FAIL;
    tp->Release();
    if (FAILED(hr)) ThumbLog(L"local: GetThumbnail 0x%08X %s", (unsigned)hr, path);
    return hr;
}

// --- The handler -----------------------------------------------------------------

class ThumbProvider : public IInitializeWithItem, public IInitializeWithFile, public IThumbnailProvider {
public:
    ThumbProvider() : m_ref(1) { InterlockedIncrement(&g_objs); }
    virtual ~ThumbProvider() { InterlockedDecrement(&g_objs); }

    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override {
        if (riid == IID_IUnknown || riid == IID_IThumbnailProvider) {
            *ppv = static_cast<IThumbnailProvider*>(this);
        } else if (riid == IID_IInitializeWithItem) {
            *ppv = static_cast<IInitializeWithItem*>(this);
        } else if (riid == IID_IInitializeWithFile) {
            *ppv = static_cast<IInitializeWithFile*>(this);
        } else {
            *ppv = nullptr;
            return E_NOINTERFACE;
        }
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&m_ref); }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG r = InterlockedDecrement(&m_ref);
        if (r == 0) delete this;
        return r;
    }

    // IInitializeWithItem
    HRESULT STDMETHODCALLTYPE Initialize(IShellItem* item, DWORD) override {
        if (!item) return E_INVALIDARG;
        PWSTR p = nullptr;
        HRESULT hr = item->GetDisplayName(SIGDN_FILESYSPATH, &p);
        if (FAILED(hr)) return hr;
        m_path = p;
        CoTaskMemFree(p);
        return S_OK;
    }
    // IInitializeWithFile
    HRESULT STDMETHODCALLTYPE Initialize(LPCWSTR path, DWORD) override {
        if (!path || !*path) return E_INVALIDARG;
        m_path = path;
        return S_OK;
    }

    // IThumbnailProvider
    HRESULT STDMETHODCALLTYPE GetThumbnail(UINT cx, HBITMAP* phbmp, WTS_ALPHATYPE* alpha) override {
        if (!phbmp || !alpha) return E_POINTER;
        *phbmp = nullptr;
        *alpha = WTSAT_UNKNOWN;
        if (m_path.empty()) return E_UNEXPECTED;
        DWORD attrs = GetFileAttributesW(m_path.c_str());
        if (attrs == INVALID_FILE_ATTRIBUTES || (attrs & FILE_ATTRIBUTE_DIRECTORY)) return E_FAIL;
        bool online = (attrs & (FILE_ATTRIBUTE_OFFLINE | FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS |
                                FILE_ATTRIBUTE_RECALL_ON_OPEN)) != 0;
        if (!online && SUCCEEDED(LocalThumbnail(m_path.c_str(), cx, phbmp, alpha)) && *phbmp) {
            ThumbLog(L"local ok cx=%u %s", cx, m_path.c_str());
            return S_OK;
        }
        std::string img = QueryThumbnail(m_path.c_str(), cx);
        if (img.empty()) {
            ThumbLog(L"server: none cx=%u online=%d %s", cx, online ? 1 : 0, m_path.c_str());
            return E_FAIL;
        }
        HRESULT hr = DecodeToBitmap(img, cx, phbmp);
        ThumbLog(L"server: %u bytes decode 0x%08X cx=%u %s", (unsigned)img.size(), (unsigned)hr, cx, m_path.c_str());
        if (FAILED(hr)) return hr;
        *alpha = WTSAT_ARGB;
        return S_OK;
    }

private:
    LONG m_ref;
    std::wstring m_path;
};

class ThumbFactory : public IClassFactory {
public:
    ThumbFactory() : m_ref(1) {}
    virtual ~ThumbFactory() {}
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
        ThumbProvider* o = new (std::nothrow) ThumbProvider();
        if (!o) return E_OUTOFMEMORY;
        HRESULT hr = o->QueryInterface(riid, ppv);
        o->Release();
        return hr;
    }
    HRESULT STDMETHODCALLTYPE LockServer(BOOL) override { return S_OK; }
private:
    LONG m_ref;
};
