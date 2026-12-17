using System.Diagnostics;
using System.IO;
using System.Net.Http;

namespace DirectMeshGui;

public static class AutoStartHelper
{
    public const string LegacyTaskName = "DirectMeshAutoStart";
    public const string ServiceName = "DirectMeshService";
    public const string ServiceUiAddr = "127.0.0.1:18620";
    public const string ServiceBaseUrl = "http://127.0.0.1:18620";

    public static string ProgramDataDir =>
        Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData), "DirectMesh");

    public static string ServiceDir => Path.Combine(ProgramDataDir, "service");
    public static string ServiceCorePath => Path.Combine(ServiceDir, "directmesh-core.exe");
    public static string ServiceConfigPath => Path.Combine(ProgramDataDir, "config.json");

    public static bool IsServiceInstalled()
    {
        var (code, _) = RunCmd("sc.exe", $"query \"{ServiceName}\"", 4000);
        return code == 0;
    }

    public static bool IsServiceRunning()
    {
        var (code, output) = RunCmd("sc.exe", $"query \"{ServiceName}\"", 4000);
        return code == 0 && output.Contains("RUNNING", StringComparison.OrdinalIgnoreCase);
    }

    public static bool IsEnabled() => IsServiceInstalled();

    public static void MigrateLegacyConfigIfNeeded()
    {
        try
        {
            Directory.CreateDirectory(ProgramDataDir);
            if (File.Exists(ServiceConfigPath)) return;

            var legacy = Path.Combine(
                Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData),
                "DirectMesh", "config.json");
            if (File.Exists(legacy))
            {
                var info = new FileInfo(legacy);
                if (info.Length > 10)
                {
                    File.Copy(legacy, ServiceConfigPath, overwrite: false);
                }
            }
        }
        catch { }
    }

    public static void RemoveLegacyScheduledTask()
    {
        try
        {
            RunCmd("schtasks.exe", $"/Delete /TN \"{LegacyTaskName}\" /F", 4000);
        }
        catch { }
    }

    public static void InstallAndStartService(Action<string> extractRuntimeToDir)
    {
        MigrateLegacyConfigIfNeeded();
        RemoveLegacyScheduledTask();

        // Stop existing service before replacing binaries so files are not locked
        if (IsServiceInstalled())
        {
            StopServiceInternal();
            Thread.Sleep(500);
        }

        Directory.CreateDirectory(ServiceDir);
        extractRuntimeToDir(ServiceDir);

        if (!File.Exists(ServiceCorePath))
            throw new FileNotFoundException($"未能释放系统服务核心文件：{ServiceCorePath}");

        var (code, output) = RunCmd(
            ServiceCorePath,
            $"--service install --ui {ServiceUiAddr} --config \"{ServiceConfigPath}\"",
            15000,
            ServiceDir);

        if (code != 0)
        {
            throw new Exception("安装并启动 Windows 系统服务失败（请确保以管理员身份运行）：" + output.Trim());
        }

        WaitForServiceApiReady(8000);
    }

    public static void EnsureServiceStarted()
    {
        if (!IsServiceInstalled()) return;
        if (!IsServiceRunning())
        {
            RunCmd("sc.exe", $"start \"{ServiceName}\"", 8000);
            WaitForServiceApiReady(6000);
        }
    }

    public static void StopServiceInternal()
    {
        if (!IsServiceInstalled()) return;
        RunCmd("sc.exe", $"stop \"{ServiceName}\"", 8000);
        for (int i = 0; i < 20; i++)
        {
            if (!IsServiceRunning()) break;
            Thread.Sleep(250);
        }
    }

    public static void StopAndUninstallService()
    {
        RemoveLegacyScheduledTask();
        if (IsServiceInstalled())
        {
            if (File.Exists(ServiceCorePath))
            {
                RunCmd(ServiceCorePath, "--service uninstall", 12000, ServiceDir);
            }
            if (IsServiceInstalled())
            {
                StopServiceInternal();
                RunCmd("sc.exe", $"delete \"{ServiceName}\"", 8000);
            }
            for (int i = 0; i < 15; i++)
            {
                if (!IsServiceInstalled()) break;
                Thread.Sleep(250);
            }
        }
    }

    public static void SetEnabled(bool enable, string? exePath = null)
    {
        if (enable)
            InstallAndStartService(CoreBridge.ExtractRuntimeTo);
        else
            StopAndUninstallService();
    }

    private static void WaitForServiceApiReady(int timeoutMs)
    {
        using var http = new HttpClient { Timeout = TimeSpan.FromSeconds(2) };
        var sw = Stopwatch.StartNew();
        while (sw.ElapsedMilliseconds < timeoutMs)
        {
            try
            {
                var r = http.GetAsync(ServiceBaseUrl + "/local/status").GetAwaiter().GetResult();
                if (r.IsSuccessStatusCode) return;
            }
            catch { }
            Thread.Sleep(200);
        }
    }

    private static (int ExitCode, string Output) RunCmd(string fileName, string arguments, int timeoutMs, string? workDir = null)
    {
        try
        {
            var psi = new ProcessStartInfo
            {
                FileName = fileName,
                Arguments = arguments,
                WorkingDirectory = string.IsNullOrEmpty(workDir) ? AppContext.BaseDirectory : workDir,
                UseShellExecute = false,
                CreateNoWindow = true,
                RedirectStandardOutput = true,
                RedirectStandardError = true
            };
            using var p = Process.Start(psi);
            if (p == null) return (-1, "无法启动进程 " + fileName);
            string stdout = p.StandardOutput.ReadToEnd();
            string stderr = p.StandardError.ReadToEnd();
            p.WaitForExit(timeoutMs);
            return (p.ExitCode, (stdout + "\n" + stderr).Trim());
        }
        catch (Exception ex)
        {
            return (-1, ex.Message);
        }
    }
}
