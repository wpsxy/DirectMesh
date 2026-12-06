using System.Diagnostics;
using System.IO;

namespace DirectMeshGui;

public static class AutoStartHelper
{
    public const string TaskName = "DirectMeshAutoStart";

    public static bool IsEnabled()
    {
        try
        {
            var psi = new ProcessStartInfo
            {
                FileName = "schtasks.exe",
                Arguments = $"/Query /TN \"{TaskName}\"",
                UseShellExecute = false,
                CreateNoWindow = true,
                RedirectStandardOutput = true,
                RedirectStandardError = true
            };
            using var p = Process.Start(psi);
            p?.WaitForExit(3000);
            return p?.ExitCode == 0;
        }
        catch
        {
            return false;
        }
    }

    public static void SetEnabled(bool enable, string? exePath = null)
    {
        exePath ??= Environment.ProcessPath ?? Path.Combine(AppContext.BaseDirectory, "DirectMesh.exe");
        string args = enable
            ? $"/Create /TN \"{TaskName}\" /SC ONLOGON /RL HIGHEST /TR \"\\\"{exePath}\\\" --minimized\" /F"
            : $"/Delete /TN \"{TaskName}\" /F";

        var psi = new ProcessStartInfo
        {
            FileName = "schtasks.exe",
            Arguments = args,
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true
        };
        using var p = Process.Start(psi);
        p?.WaitForExit(5000);
        if (enable && (p == null || p.ExitCode != 0))
        {
            var err = p?.StandardError.ReadToEnd() ?? "未知错误";
            throw new Exception("配置开机自动启动失败（请确保以管理员身份运行）：" + err.Trim());
        }
    }
}
