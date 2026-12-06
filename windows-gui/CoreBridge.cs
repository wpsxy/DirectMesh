using System.Diagnostics;
using System.IO;
using System.Net;
using System.Net.Http;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;

namespace DirectMeshGui;

public sealed class CoreBridge : IDisposable
{
    private readonly HttpClient _http = new() { Timeout = TimeSpan.FromSeconds(15) };
    private Process? _coreProc;
    private IntPtr _jobHandle = IntPtr.Zero;
    private string _baseUrl = "";

    public bool IsRunning => _coreProc != null && !_coreProc.HasExited;

    public async Task StartAsync()
    {
        var port = FindFreePort();
        _baseUrl = $"http://127.0.0.1:{port}";

        var (workDir, corePath) = EnsureRuntimeFiles();

        var psi = new ProcessStartInfo
        {
            FileName = corePath,
            Arguments = $"--nogui --ui 127.0.0.1:{port}",
            WorkingDirectory = workDir,
            UseShellExecute = false,
            CreateNoWindow = true,
            WindowStyle = ProcessWindowStyle.Hidden
        };

        _coreProc = Process.Start(psi) ?? throw new Exception("无法启动 directmesh-core.exe");
        BindToKillOnCloseJob(_coreProc);

        // Wait until core local HTTP API responds
        for (int i = 0; i < 40; i++)
        {
            try
            {
                var r = await _http.GetAsync(_baseUrl + "/local/status");
                if (r.IsSuccessStatusCode) return;
            }
            catch
            {
                // still starting
            }
            if (_coreProc.HasExited)
                throw new Exception($"核心引擎启动后意外退出 (exit code {_coreProc.ExitCode})");
            await Task.Delay(120);
        }
        throw new Exception("等待核心引擎就绪超时");
    }

    private static (string workDir, string corePath) EnsureRuntimeFiles()
    {
        // Prefer co-located files if both exist next to DirectMesh.exe
        var exeDir = AppContext.BaseDirectory;
        var localCore = Path.Combine(exeDir, "directmesh-core.exe");
        var localWintun = Path.Combine(exeDir, "wintun.dll");
        if (File.Exists(localCore) && File.Exists(localWintun))
            return (exeDir, localCore);

        // Extract embedded core + wintun.dll into %LOCALAPPDATA%\DirectMesh\runtime
        var runtimeDir = Path.Combine(
            Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
            "DirectMesh", "runtime");
        Directory.CreateDirectory(runtimeDir);

        var corePath = Path.Combine(runtimeDir, "directmesh-core.exe");
        var wintunPath = Path.Combine(runtimeDir, "wintun.dll");

        ExtractEmbeddedIfNeeded("DirectMeshGui.Embedded.directmesh-core.exe", corePath);
        ExtractEmbeddedIfNeeded("DirectMeshGui.Embedded.wintun.dll", wintunPath);

        if (!File.Exists(corePath))
            throw new FileNotFoundException($"无法释放核心引擎文件：{corePath}");
        return (runtimeDir, corePath);
    }

    private static void ExtractEmbeddedIfNeeded(string resourceName, string targetPath)
    {
        var asm = typeof(CoreBridge).Assembly;
        using var stream = asm.GetManifestResourceStream(resourceName)
            ?? throw new FileNotFoundException($"内置资源缺失：{resourceName}");

        using var ms = new MemoryStream();
        stream.CopyTo(ms);
        var embeddedBytes = ms.ToArray();
        var embeddedHash = System.Security.Cryptography.SHA256.HashData(embeddedBytes);

        if (File.Exists(targetPath))
        {
            try
            {
                var existingHash = System.Security.Cryptography.SHA256.HashData(File.ReadAllBytes(targetPath));
                if (existingHash.SequenceEqual(embeddedHash))
                    return;
            }
            catch { }
        }

        try
        {
            File.WriteAllBytes(targetPath, embeddedBytes);
        }
        catch (IOException) when (File.Exists(targetPath))
        {
            // File locked by another instance; keep existing
        }
    }

    private static int FindFreePort()
    {
        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        int port = ((IPEndPoint)listener.LocalEndpoint).Port;
        listener.Stop();
        return port;
    }

    private async Task EnsureAliveAsync()
    {
        if (!IsRunning)
        {
            Shutdown();
            await StartAsync();
        }
    }

    public async Task<EngineStatusDto?> GetStatusAsync()
    {
        await EnsureAliveAsync();
        var resp = await _http.GetAsync(_baseUrl + "/local/status");
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync();
        return JsonSerializer.Deserialize<EngineStatusDto>(json);
    }

    public async Task<EngineStatusDto> AuthAsync(string action, string serverUrl, string username, string password, string deviceName)
    {
        return await PostJsonAsync<EngineStatusDto>("/local/auth", new
        {
            action,
            server_url = serverUrl,
            username,
            password,
            device_name = deviceName
        });
    }

    public Task<EngineStatusDto> ConnectAsync() => PostJsonAsync<EngineStatusDto>("/local/connect", new { });
    public Task<EngineStatusDto> DisconnectAsync() => PostJsonAsync<EngineStatusDto>("/local/disconnect", new { });
    public Task<EngineStatusDto> LogoutAsync() => PostJsonAsync<EngineStatusDto>("/local/logout", new { });
    public Task RetryPeerAsync(string deviceId) => PostJsonAsync<object>("/local/retry", new { device_id = deviceId });
    public Task<PingResultDto> PingAsync(string ip) => PostJsonAsync<PingResultDto>("/local/ping", new { ip });

    private async Task<T> PostJsonAsync<T>(string path, object body)
    {
        await EnsureAliveAsync();
        HttpResponseMessage resp;
        try
        {
            var content = new StringContent(JsonSerializer.Serialize(body), Encoding.UTF8, "application/json");
            resp = await _http.PostAsync(_baseUrl + path, content);
        }
        catch (HttpRequestException)
        {
            // Core may have exited unexpectedly; restart once and retry
            Shutdown();
            await StartAsync();
            var content = new StringContent(JsonSerializer.Serialize(body), Encoding.UTF8, "application/json");
            resp = await _http.PostAsync(_baseUrl + path, content);
        }
        var text = await resp.Content.ReadAsStringAsync();
        if (!resp.IsSuccessStatusCode)
        {
            var err = JsonSerializer.Deserialize<ErrorDto>(text);
            throw new Exception(string.IsNullOrWhiteSpace(err?.Error) ? $"操作失败 (HTTP {(int)resp.StatusCode})" : err.Error);
        }
        return JsonSerializer.Deserialize<T>(text)!;
    }

    public void Shutdown()
    {
        try
        {
            if (IsRunning)
            {
                _http.PostAsync(_baseUrl + "/local/disconnect", new StringContent("{}", Encoding.UTF8, "application/json"))
                     .Wait(1500);
            }
        }
        catch { }

        try
        {
            if (_coreProc != null && !_coreProc.HasExited)
            {
                _coreProc.Kill(entireProcessTree: true);
                _coreProc.WaitForExit(1500);
            }
        }
        catch { }

        if (_jobHandle != IntPtr.Zero)
        {
            CloseHandle(_jobHandle);
            _jobHandle = IntPtr.Zero;
        }
    }

    public void Dispose()
    {
        Shutdown();
        _http.Dispose();
    }

    // Windows Job Object ensures child core process dies immediately if GUI terminates unexpectedly
    private void BindToKillOnCloseJob(Process proc)
    {
        try
        {
            _jobHandle = CreateJobObject(IntPtr.Zero, null);
            if (_jobHandle == IntPtr.Zero) return;
            var info = new JOBOBJECT_EXTENDED_LIMIT_INFORMATION
            {
                BasicLimitInformation = new JOBOBJECT_BASIC_LIMIT_INFORMATION
                {
                    LimitFlags = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
                }
            };
            int len = Marshal.SizeOf(typeof(JOBOBJECT_EXTENDED_LIMIT_INFORMATION));
            IntPtr ptr = Marshal.AllocHGlobal(len);
            try
            {
                Marshal.StructureToPtr(info, ptr, false);
                SetInformationJobObject(_jobHandle, 9, ptr, (uint)len);
                AssignProcessToJobObject(_jobHandle, proc.Handle);
            }
            finally
            {
                Marshal.FreeHGlobal(ptr);
            }
        }
        catch { }
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode)]
    private static extern IntPtr CreateJobObject(IntPtr lpJobAttributes, string? lpName);

    [DllImport("kernel32.dll")]
    private static extern bool SetInformationJobObject(IntPtr hJob, int infoType, IntPtr lpJobObjectInfo, uint cbJobObjectInfoLength);

    [DllImport("kernel32.dll")]
    private static extern bool AssignProcessToJobObject(IntPtr hJob, IntPtr hProcess);

    [DllImport("kernel32.dll")]
    private static extern bool CloseHandle(IntPtr hObject);

    [StructLayout(LayoutKind.Sequential)]
    private struct JOBOBJECT_BASIC_LIMIT_INFORMATION
    {
        public long PerProcessUserTimeLimit;
        public long PerJobUserTimeLimit;
        public uint LimitFlags;
        public UIntPtr MinimumWorkingSetSize;
        public UIntPtr MaximumWorkingSetSize;
        public uint ActiveProcessLimit;
        public UIntPtr Affinity;
        public uint PriorityClass;
        public uint SchedulingClass;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct IO_COUNTERS
    {
        public ulong ReadOperationCount;
        public ulong WriteOperationCount;
        public ulong OtherOperationCount;
        public ulong ReadTransferCount;
        public ulong WriteTransferCount;
        public ulong OtherTransferCount;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct JOBOBJECT_EXTENDED_LIMIT_INFORMATION
    {
        public JOBOBJECT_BASIC_LIMIT_INFORMATION BasicLimitInformation;
        public IO_COUNTERS IoInfo;
        public UIntPtr ProcessMemoryLimit;
        public UIntPtr JobMemoryLimit;
        public UIntPtr PeakProcessMemoryUsed;
        public UIntPtr PeakJobMemoryUsed;
    }
}
