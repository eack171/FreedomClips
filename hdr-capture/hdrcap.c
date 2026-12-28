// hdrcap: captures an HDR display and writes ordinary (SDR) NV12 frames to a named pipe.
// The colour conversion runs in a pixel shader, so it works on any Direct3D 11 graphics card.
//
//   hdrcap --pipe NAME --adapter N --output N --region X,Y,W,H --size W,H --fps N [--gain 1.0] [--cursor 1] [--test]
//
// It prints "ready" once the pipe exists. Exit codes: 0 reader left, 2 bad arguments, 3 no device,
// 4 display can't be captured, 5 display changed (start again).
#define COBJMACROS
#define INITGUID
#include <windows.h>
#include <initguid.h>
#include <d3d11.h>
#include <d3dcompiler.h>
#include <dxgi1_6.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *HLSL =
"Texture2D<float4> src:register(t0); Texture2D<float4> cur:register(t1); SamplerState s:register(s0);\n"
"cbuffer C:register(b0){ float4 reg; float4 box; float4 cr; float2 stp; float scale; float hdr; };\n" // reg: source part, box: picture inside the output, cr: cursor
"struct V{float4 p:SV_Position; float2 t:TEXCOORD0;};\n"
"V vs(uint i:SV_VertexID){ V o; o.t=float2((i<<1)&2,i&2); o.p=float4(o.t*float2(2,-2)+float2(-1,1),0,1); return o; }\n"
"float3 lin(float3 c){ return c<=0.04045 ? c/12.92 : pow((c+0.055)/1.055,2.4); }\n"
"float3 enc(float3 c){ return c<=0.0031308 ? c*12.92 : 1.055*pow(c,1/2.4)-0.055; }\n"
"float3 one(float2 u){ float3 c=src.SampleLevel(s,u,0).rgb; if(hdr<0.5) c=lin(saturate(c)); return max(c,0); }\n"
"float3 rgb(float2 t){\n"
"  float2 q=(t-box.xy)/box.zw; if(any(q<0)||any(q>1)) return 0;\n"
"  float2 u=reg.xy+q*reg.zw; float2 d=stp*0.25;\n"
"  float3 c=(one(u+d*float2(-1,-1))+one(u+d*float2(1,-1))+one(u+d*float2(-1,1))+one(u+d*float2(1,1)))*0.25;\n"
"  if(hdr>0.5){\n"                                    // 1.0 in scRGB is 80 nits; bring the display's own white to 1.0
"    c*=scale; float m=max(c.r,max(c.g,c.b)); const float k=0.6;\n"
"    if(m>k){ float n=k+(1-k)*(m-k)/(m-k+(1-k)); float3 h=c*(n/m); c=lerp(h,n.xxx,saturate((m-2)/14)*0.6); }\n" // roll highlights off instead of clipping them
"  }\n"
"  if(cr.z>0){ float2 k=(u-cr.xy)/cr.zw; if(all(k>=0)&&all(k<1)){ float4 a=cur.SampleLevel(s,k,0); c=lerp(c,lin(a.rgb),a.a); } }\n"
"  return enc(saturate(c)); }\n"
"float ps_y(V i):SV_Target{ float3 c=rgb(i.t); return (16+219*dot(c,float3(0.2126,0.7152,0.0722)))/255; }\n"
"float2 ps_uv(V i):SV_Target{ float3 c=rgb(i.t); float y=dot(c,float3(0.2126,0.7152,0.0722));\n"
"  return (128+224*float2((c.b-y)/1.8556,(c.r-y)/1.5748))/255; }\n";

typedef struct { float reg[4], box[4], cr[4], step[2], scale, hdr; } Consts;

static void die(int code, const char *what, HRESULT hr) { fprintf(stderr, "%s (0x%08lx)\n", what, (unsigned long)hr); fflush(stderr); ExitProcess(code); }

// How bright this display shows ordinary white, in nits. Windows' "SDR content brightness" slider.
static float white_nits(const WCHAR *device) {
    UINT32 np = 0, nm = 0;
    float nits = 200;
    if (GetDisplayConfigBufferSizes(QDC_ONLY_ACTIVE_PATHS, &np, &nm)) return nits;
    DISPLAYCONFIG_PATH_INFO *p = calloc(np, sizeof *p); DISPLAYCONFIG_MODE_INFO *m = calloc(nm, sizeof *m);
    if (!QueryDisplayConfig(QDC_ONLY_ACTIVE_PATHS, &np, p, &nm, m, NULL))
        for (UINT32 i = 0; i < np; i++) {
            DISPLAYCONFIG_SOURCE_DEVICE_NAME n = {0};
            n.header.type = DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME; n.header.size = sizeof n;
            n.header.adapterId = p[i].sourceInfo.adapterId; n.header.id = p[i].sourceInfo.id;
            if (DisplayConfigGetDeviceInfo(&n.header) || wcscmp(n.viewGdiDeviceName, device)) continue;
            struct { DISPLAYCONFIG_DEVICE_INFO_HEADER header; ULONG level; } w = {0};
            w.header.type = 11; w.header.size = sizeof w; // SDR white level
            w.header.adapterId = p[i].targetInfo.adapterId; w.header.id = p[i].targetInfo.id;
            if (!DisplayConfigGetDeviceInfo(&w.header) && w.level) nits = w.level / 1000.0f * 80;
        }
    free(p); free(m);
    return nits < 80 ? 80 : nits > 1000 ? 1000 : nits;
}

static unsigned short f2half(float f) { unsigned b; memcpy(&b, &f, 4); int e = (int)((b >> 23) & 255) - 112; if (e <= 0) return 0; if (e > 30) return 0x7bff; return (unsigned short)(((b >> 16) & 0x8000) | (e << 10) | ((b >> 13) & 1023)); }

int main(int argc, char **argv) {
    const char *pipe = NULL; int adapter = 0, output = 0, rx = 0, ry = 0, rw = 0, rh = 0, W = 0, H = 0, fps = 60, cursor = 1, test = 0; float gain = 1;
    for (int i = 1; i < argc; i++) {
        const char *v = i + 1 < argc ? argv[i + 1] : "";
        if (!strcmp(argv[i], "--test")) { test = 1; continue; }
        if (!strcmp(argv[i], "--pipe")) pipe = v; else if (!strcmp(argv[i], "--adapter")) adapter = atoi(v); else if (!strcmp(argv[i], "--output")) output = atoi(v);
        else if (!strcmp(argv[i], "--region")) sscanf(v, "%d,%d,%d,%d", &rx, &ry, &rw, &rh); else if (!strcmp(argv[i], "--size")) sscanf(v, "%d,%d", &W, &H);
        else if (!strcmp(argv[i], "--fps")) fps = atoi(v); else if (!strcmp(argv[i], "--gain")) gain = (float)atof(v); else if (!strcmp(argv[i], "--cursor")) cursor = atoi(v);
        i++;
    }
    if (!pipe || W < 16 || H < 16 || W > 8192 || H > 8192 || (W | H) & 1 || fps < 1 || fps > 240) die(2, "bad arguments", 0);
    HMODULE u = GetModuleHandleA("user32.dll");
    BOOL(WINAPI * dpi)(HANDLE) = (void *)GetProcAddress(u, "SetProcessDpiAwarenessContext");
    if (dpi) dpi((HANDLE)-4); // HDR capture is refused without this

    HRESULT hr; IDXGIFactory1 *fac; IDXGIAdapter1 *ad; IDXGIOutput *o = NULL; ID3D11Device *dev; ID3D11DeviceContext *ctx;
    if (FAILED(hr = CreateDXGIFactory1(&IID_IDXGIFactory1, (void **)&fac))) die(3, "no DXGI", hr);
    if (FAILED(hr = IDXGIFactory1_EnumAdapters1(fac, adapter, &ad))) die(3, "no such graphics card", hr);
    if (FAILED(hr = D3D11CreateDevice((IDXGIAdapter *)ad, D3D_DRIVER_TYPE_UNKNOWN, NULL, 0, NULL, 0, D3D11_SDK_VERSION, &dev, NULL, &ctx))) die(3, "no Direct3D 11", hr);

    IDXGIOutputDuplication *dup = NULL; DXGI_OUTPUT_DESC od = {0}; int hdr = 1, sw = 0, sh = 0;
    ID3D11Texture2D *desk = NULL; ID3D11ShaderResourceView *dsrv = NULL; D3D11_TEXTURE2D_DESC td = {0};
    float white = 200;
    if (test) { // grey steps from black to 2000 nits, then red, green, blue and an SDR white patch
        sw = 1280; sh = 720; unsigned short *px = malloc(sw * sh * 8);
        static const float nit[8] = {0, 20, 80, 200, 400, 800, 1200, 2000};
        for (int y = 0; y < sh; y++) for (int x = 0; x < sw; x++) {
            float c[3]; int k = x / 160;
            if (y < sh / 2) c[0] = c[1] = c[2] = nit[k] / 80; else { c[0] = c[1] = c[2] = 0; if (k == 3 || k == 7) c[0] = c[1] = c[2] = 2.5f; else c[k % 4] = k < 4 ? 2.5f : 12.5f; }
            unsigned short *q = px + (y * sw + x) * 4; for (int i = 0; i < 3; i++) q[i] = f2half(c[i]); q[3] = 0x3c00;
        }
        D3D11_TEXTURE2D_DESC t = {sw, sh, 1, 1, DXGI_FORMAT_R16G16B16A16_FLOAT, {1, 0}, D3D11_USAGE_DEFAULT, D3D11_BIND_SHADER_RESOURCE, 0, 0}; D3D11_SUBRESOURCE_DATA sd = {px, sw * 8, 0};
        if (FAILED(hr = ID3D11Device_CreateTexture2D(dev, &t, &sd, &desk))) die(4, "test texture", hr);
    } else {
        IDXGIOutput5 *o5;
        if (FAILED(hr = IDXGIAdapter1_EnumOutputs(ad, output, &o))) die(4, "no such display", hr);
        IDXGIOutput_GetDesc(o, &od);
        if (FAILED(hr = IDXGIOutput_QueryInterface(o, &IID_IDXGIOutput5, (void **)&o5))) die(4, "Windows is too old for HDR capture", hr);
        DXGI_FORMAT want[2] = {DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_FORMAT_B8G8R8A8_UNORM};
        for (int t = 0; t < 5; t++) { if (SUCCEEDED(hr = IDXGIOutput5_DuplicateOutput1(o5, (IUnknown *)dev, 0, 2, want, &dup))) break; Sleep(150); }
        if (!dup) die(4, "the display refused capture", hr);
        DXGI_OUTDUPL_DESC dd; IDXGIOutputDuplication_GetDesc(dup, &dd);
        if (dd.Rotation > DXGI_MODE_ROTATION_IDENTITY) die(4, "turned displays aren't supported here", 0);
        sw = dd.ModeDesc.Width; sh = dd.ModeDesc.Height; white = white_nits(od.DeviceName);
    }
    if (rw < 16 || rh < 16) { rx = ry = 0; rw = sw; rh = sh; }
    fprintf(stderr, "source %dx%d, white %.0f nits\n", sw, sh, white);

    ID3DBlob *b[3] = {0}, *err = NULL; const char *ent[3] = {"vs", "ps_y", "ps_uv"}, *mod[3] = {"vs_4_0", "ps_4_0", "ps_4_0"};
    for (int i = 0; i < 3; i++) if (FAILED(hr = D3DCompile(HLSL, strlen(HLSL), NULL, NULL, NULL, ent[i], mod[i], 0, 0, &b[i], &err))) die(3, err ? (char *)ID3D10Blob_GetBufferPointer(err) : "shader", hr);
    ID3D11VertexShader *vs; ID3D11PixelShader *ps[2]; ID3D11SamplerState *smp; ID3D11Buffer *cb;
    ID3D11Device_CreateVertexShader(dev, ID3D10Blob_GetBufferPointer(b[0]), ID3D10Blob_GetBufferSize(b[0]), NULL, &vs);
    for (int i = 0; i < 2; i++) ID3D11Device_CreatePixelShader(dev, ID3D10Blob_GetBufferPointer(b[i + 1]), ID3D10Blob_GetBufferSize(b[i + 1]), NULL, &ps[i]);
    D3D11_SAMPLER_DESC smd = {D3D11_FILTER_MIN_MAG_LINEAR_MIP_POINT, D3D11_TEXTURE_ADDRESS_CLAMP, D3D11_TEXTURE_ADDRESS_CLAMP, D3D11_TEXTURE_ADDRESS_CLAMP, 0, 1, D3D11_COMPARISON_NEVER, {0}, 0, D3D11_FLOAT32_MAX};
    ID3D11Device_CreateSamplerState(dev, &smd, &smp);
    D3D11_BUFFER_DESC bd = {(sizeof(Consts) + 15) & ~15u, D3D11_USAGE_DEFAULT, D3D11_BIND_CONSTANT_BUFFER, 0, 0, 0}; ID3D11Device_CreateBuffer(dev, &bd, NULL, &cb);
    enum { RING = 3 };
    ID3D11Texture2D *rt[2], *st[RING][2]; ID3D11RenderTargetView *rtv[2]; const int pw[2] = {W, W / 2}, ph[2] = {H, H / 2}; const DXGI_FORMAT pf[2] = {DXGI_FORMAT_R8_UNORM, DXGI_FORMAT_R8G8_UNORM};
    for (int i = 0; i < 2; i++) {
        D3D11_TEXTURE2D_DESC t = {pw[i], ph[i], 1, 1, pf[i], {1, 0}, D3D11_USAGE_DEFAULT, D3D11_BIND_RENDER_TARGET, 0, 0};
        if (FAILED(hr = ID3D11Device_CreateTexture2D(dev, &t, NULL, &rt[i])) || FAILED(hr = ID3D11Device_CreateRenderTargetView(dev, (ID3D11Resource *)rt[i], NULL, &rtv[i]))) die(3, "render target", hr);
        t.Usage = D3D11_USAGE_STAGING; t.BindFlags = 0; t.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        for (int k = 0; k < RING; k++) if (FAILED(hr = ID3D11Device_CreateTexture2D(dev, &t, NULL, &st[k][i]))) die(3, "staging", hr);
    }

    HANDLE pp = CreateNamedPipeA(pipe, PIPE_ACCESS_OUTBOUND | FILE_FLAG_FIRST_PIPE_INSTANCE, PIPE_TYPE_BYTE | PIPE_WAIT | PIPE_REJECT_REMOTE_CLIENTS, 1, W * H * 3, 0, 0, NULL);
    if (pp == INVALID_HANDLE_VALUE) die(2, "pipe", GetLastError());
    printf("ready\n"); fflush(stdout);
    if (!ConnectNamedPipe(pp, NULL) && GetLastError() != ERROR_PIPE_CONNECTED) return 0;

    BYTE *frame = calloc(W * H * 3 / 2, 1); memset(frame, 16, W * H); memset(frame + W * H, 128, W * H / 2);
    ID3D11Texture2D *ctex = NULL; ID3D11ShaderResourceView *csrv = NULL; int cw = 0, chh = 0, cx = 0, cy = 0, cvis = 0;
    LARGE_INTEGER f, t0, now; QueryPerformanceFrequency(&f); QueryPerformanceCounter(&t0);
    long long sent = 0, drawn = 0, got = 0; timeBeginPeriod(1);
    for (;;) {
        // take the newest picture of the display
        int fresh = test && !dsrv;
        if (dup) {
            IDXGIResource *res = NULL; DXGI_OUTDUPL_FRAME_INFO fi;
            hr = IDXGIOutputDuplication_AcquireNextFrame(dup, 0, &fi, &res);
            if (hr == S_OK) {
                if (fi.LastMouseUpdateTime.QuadPart) { cvis = fi.PointerPosition.Visible; if (cvis) { cx = fi.PointerPosition.Position.x; cy = fi.PointerPosition.Position.y; } fresh = 1; }
                if (cursor && fi.PointerShapeBufferSize) {
                    BYTE *sb = malloc(fi.PointerShapeBufferSize); UINT need; DXGI_OUTDUPL_POINTER_SHAPE_INFO si;
                    if (SUCCEEDED(IDXGIOutputDuplication_GetFramePointerShape(dup, fi.PointerShapeBufferSize, sb, &need, &si))) {
                        int mono = si.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MONOCHROME, ww = si.Width, hh = mono ? si.Height / 2 : si.Height; DWORD *px = malloc(ww * hh * 4);
                        for (int y = 0; y < hh; y++) for (int x = 0; x < ww; x++) {
                            if (mono) { int a = sb[y * si.Pitch + x / 8] >> (7 - x % 8) & 1, xo = sb[(y + hh) * si.Pitch + x / 8] >> (7 - x % 8) & 1; px[y * ww + x] = a ? (xo ? 0xFF808080 : 0) : (xo ? 0xFFFFFFFF : 0xFF000000); }
                            else { DWORD c = ((DWORD *)(sb + y * si.Pitch))[x]; if (si.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MASKED_COLOR) c = (c >> 24) ? ((c & 0xFFFFFF) ? (0x80000000 | (c & 0xFFFFFF)) : 0) : (0xFF000000 | c); px[y * ww + x] = c; }
                        }
                        if (csrv) ID3D11ShaderResourceView_Release(csrv); if (ctex) ID3D11Texture2D_Release(ctex); csrv = NULL; ctex = NULL;
                        D3D11_TEXTURE2D_DESC t = {ww, hh, 1, 1, DXGI_FORMAT_B8G8R8A8_UNORM, {1, 0}, D3D11_USAGE_IMMUTABLE, D3D11_BIND_SHADER_RESOURCE, 0, 0}; D3D11_SUBRESOURCE_DATA sd = {px, ww * 4, 0};
                        if (SUCCEEDED(ID3D11Device_CreateTexture2D(dev, &t, &sd, &ctex))) ID3D11Device_CreateShaderResourceView(dev, (ID3D11Resource *)ctex, NULL, &csrv);
                        cw = ww; chh = hh; free(px);
                    }
                    free(sb);
                }
                if (res && (fi.LastPresentTime.QuadPart || !desk)) {
                    ID3D11Texture2D *tx; IDXGIResource_QueryInterface(res, &IID_ID3D11Texture2D, (void **)&tx);
                    if (!desk) {
                        ID3D11Texture2D_GetDesc(tx, &td); hdr = td.Format == DXGI_FORMAT_R16G16B16A16_FLOAT;
                        td.BindFlags = D3D11_BIND_SHADER_RESOURCE; td.MiscFlags = 0; td.CPUAccessFlags = 0; td.Usage = D3D11_USAGE_DEFAULT; td.MipLevels = 1;
                        if (FAILED(hr = ID3D11Device_CreateTexture2D(dev, &td, NULL, &desk))) die(3, "copy texture", hr);
                    }
                    ID3D11DeviceContext_CopyResource(ctx, (ID3D11Resource *)desk, (ID3D11Resource *)tx); ID3D11Texture2D_Release(tx); fresh = 1;
                }
                if (res) IDXGIResource_Release(res);
                IDXGIOutputDuplication_ReleaseFrame(dup);
            } else if (hr != DXGI_ERROR_WAIT_TIMEOUT) die(5, "the display changed", hr);
        }
        if (desk && !dsrv && FAILED(hr = ID3D11Device_CreateShaderResourceView(dev, (ID3D11Resource *)desk, NULL, &dsrv))) die(3, "source view", hr);
        if (dsrv && (fresh || drawn < RING)) {
            double sa = (double)rw / rh, da = (double)W / H; float bw = 1, bh = 1;
            if (sa > da * 1.005) bh = (float)(da / sa); else if (sa < da * 0.995) bw = (float)(sa / da); // keep the shape, add bars
            Consts c = {{(float)rx / sw, (float)ry / sh, (float)rw / sw, (float)rh / sh}, {(1 - bw) / 2, (1 - bh) / 2, bw, bh}, {0}, {(float)rw / sw / (W * bw), (float)rh / sh / (H * bh)}, 80 / white * gain, (float)hdr};
            if (cursor && cvis && csrv) { c.cr[0] = (float)cx / sw; c.cr[1] = (float)cy / sh; c.cr[2] = (float)cw / sw; c.cr[3] = (float)chh / sh; }
            ID3D11DeviceContext_UpdateSubresource(ctx, (ID3D11Resource *)cb, 0, NULL, &c, 0, 0);
            ID3D11ShaderResourceView *sv[2] = {dsrv, csrv};
            ID3D11DeviceContext_IASetPrimitiveTopology(ctx, D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
            ID3D11DeviceContext_VSSetShader(ctx, vs, NULL, 0); ID3D11DeviceContext_PSSetConstantBuffers(ctx, 0, 1, &cb); ID3D11DeviceContext_PSSetSamplers(ctx, 0, 1, &smp); ID3D11DeviceContext_PSSetShaderResources(ctx, 0, 2, sv);
            int k = (int)(drawn % RING);
            for (int i = 0; i < 2; i++) {
                D3D11_VIEWPORT vp = {0, 0, (float)pw[i], (float)ph[i], 0, 1};
                ID3D11DeviceContext_OMSetRenderTargets(ctx, 1, &rtv[i], NULL); ID3D11DeviceContext_RSSetViewports(ctx, 1, &vp); ID3D11DeviceContext_PSSetShader(ctx, ps[i], NULL, 0);
                ID3D11DeviceContext_Draw(ctx, 3, 0); ID3D11DeviceContext_CopyResource(ctx, (ID3D11Resource *)st[k][i], (ID3D11Resource *)rt[i]);
            }
            ID3D11DeviceContext_Flush(ctx); drawn++;
        }
        // read back frames that finished drawing, without ever making the game wait
        while (got < drawn) {
            int k = (int)(got % RING), must = drawn - got >= RING; D3D11_MAPPED_SUBRESOURCE m;
            hr = ID3D11DeviceContext_Map(ctx, (ID3D11Resource *)st[k][1], 0, D3D11_MAP_READ, must ? 0 : D3D11_MAP_FLAG_DO_NOT_WAIT, &m);
            if (hr == DXGI_ERROR_WAS_STILL_DRAWING) break;
            if (FAILED(hr)) die(5, "the graphics card was reset", hr);
            for (int y = 0; y < H / 2; y++) memcpy(frame + W * H + y * W, (BYTE *)m.pData + y * m.RowPitch, W);
            ID3D11DeviceContext_Unmap(ctx, (ID3D11Resource *)st[k][1], 0);
            if (FAILED(hr = ID3D11DeviceContext_Map(ctx, (ID3D11Resource *)st[k][0], 0, D3D11_MAP_READ, 0, &m))) die(5, "the graphics card was reset", hr);
            for (int y = 0; y < H; y++) memcpy(frame + y * W, (BYTE *)m.pData + y * m.RowPitch, W);
            ID3D11DeviceContext_Unmap(ctx, (ID3D11Resource *)st[k][0], 0); got++;
        }
        // steady frame rate by the clock: repeat a frame if we're behind
        QueryPerformanceCounter(&now); long long due = (now.QuadPart - t0.QuadPart) * fps / f.QuadPart + 1;
        while (sent < due) {
            DWORD n = 0, all = W * H * 3 / 2, at = 0;
            while (at < all) { if (!WriteFile(pp, frame + at, all - at, &n, NULL)) return 0; at += n; }
            sent++;
        }
        QueryPerformanceCounter(&now); double wait = ((double)sent / fps - (double)(now.QuadPart - t0.QuadPart) / f.QuadPart) * 1000;
        if (wait > 1) Sleep((DWORD)wait);
    }
}
