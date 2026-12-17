using System.Diagnostics;
using System.IO;
using System.Windows;
using Microsoft.Win32;

namespace DirectMeshSetup;

public static class SetupLogic
{
    private const string AutoStartTaskName = "DirectMeshAutoStart";
    private const string WinServiceName = "DirectMeshService";
    private const string UninstallRegPath = @"SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\DirectMesh";

    public static void Install(string installDir, bool createDesktop, bool createStartMenu, bool enableAutoStart, Action<int, string> report)
    {
        report(10, "正在停止旧版服务与运行中的 DirectMesh...");
        StopServiceAndProcesses();

        report(30, "正在创建安装目录并释放程序文件...");
        Directory.CreateDirectory(installDir);

        string exeTarget = Path.Combine(installDir, "DirectMesh.exe");
        ExtractPayload("DirectMeshSetup.Payload.DirectMesh.exe", exeTarget);

        string uninstTarget = Path.Combine(installDir, "Uninstall.exe");
        string? currentSetup = Environment.ProcessPath;
        if (!string.IsNullOrEmpty(currentSetup) && !currentSetup.Equals(uninstTarget, StringComparison.OrdinalIgnoreCase))
        {
            File.Copy(currentSetup, uninstTarget, overwrite: true);
        }

        report(60, "正在创建快捷方式...");
        if (createDesktop)
        {
            string desktopDir = Environment.GetFolderPath(Environment.SpecialFolder.CommonDesktopDirectory);
            CreateShortcut(Path.Combine(desktopDir, "DirectMesh.lnk"), exeTarget, "", installDir, "DirectMesh 纯直连虚拟组网");
        }
        if (createStartMenu)
        {
            string startDir = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonPrograms), "DirectMesh");
            Directory.CreateDirectory(startDir);
            CreateShortcut(Path.Combine(startDir, "DirectMesh.lnk"), exeTarget, "", installDir, "DirectMesh 纯直连虚拟组网");
            CreateShortcut(Path.Combine(startDir, "卸载 DirectMesh.lnk"), uninstTarget, "--uninstall", installDir, "卸载 DirectMesh");
        }

        report(78, enableAutoStart
            ? "正在注册并启动 Windows 系统服务（开机未登录可自动组网）..."
            : "正在清理旧版系统服务与自启项...");
        ConfigureWindowsService(enableAutoStart, exeTarget);

        report(92, "正在注册 Windows 卸载程序信息...");
        using (var key = Registry.LocalMachine.CreateSubKey(UninstallRegPath))
        {
            key.SetValue("DisplayName", "DirectMesh 纯直连虚拟组网");
            key.SetValue("DisplayVersion", "1.3.0");
            key.SetValue("Publisher", "DirectMesh Author (wpsxy800@gmail.com)");
            key.SetValue("InstallLocation", installDir);
            key.SetValue("DisplayIcon", exeTarget);
            key.SetValue("UninstallString", $"\"{uninstTarget}\" --uninstall");
            key.SetValue("NoModify", 1, RegistryValueKind.DWord);
            key.SetValue("NoRepair", 1, RegistryValueKind.DWord);
            key.SetValue("Comments", "本软件完全免费 可以自由复制传播，版权归原作者所有");
        }

        report(100, "安装完成");
    }

    public static void LaunchInstalledApp(string installDir)
    {
        string exe = Path.Combine(installDir, "DirectMesh.exe");
        if (File.Exists(exe))
        {
            Process.Start(new ProcessStartInfo
            {
                FileName = exe,
                WorkingDirectory = installDir,
                UseShellExecute = true
            });
        }
    }

    public static void RunInteractiveUninstall()
    {
        var ans = MessageBox.Show(
            "确定要卸载 DirectMesh 并移除 Windows 系统服务与开机自启项吗？",
            "卸载 DirectMesh",
            MessageBoxButton.YesNo,
            MessageBoxImage.Question);
        if (ans != MessageBoxResult.Yes) return;

        try
        {
            string? installDir = null;
            using (var key = Registry.LocalMachine.OpenSubKey(UninstallRegPath))
            {
                installDir = key?.GetValue("InstallLocation") as string;
            }
            string installedExe = string.IsNullOrWhiteSpace(installDir) ? "" : Path.Combine(installDir, "DirectMesh.exe");
            ConfigureWindowsService(false, installedExe);
            StopServiceAndProcesses();

            string svcDir = Path.Combine(
                Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData),
                "DirectMesh", "service");
            if (Directory.Exists(svcDir))
            {
                try { Directory.Delete(svcDir, recursive: true); } catch { }
            }

            string desktopLnk = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonDesktopDirectory), "DirectMesh.lnk");
            if (File.Exists(desktopLnk)) File.Delete(desktopLnk);

            string startDir = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonPrograms), "DirectMesh");
            if (Directory.Exists(startDir)) Directory.Delete(startDir, recursive: true);

            Registry.LocalMachine.DeleteSubKeyTree(UninstallRegPath, throwOnMissingSubKey: false);

            if (!string.IsNullOrWhiteSpace(installDir) && Directory.Exists(installDir))
            {
                // Schedule folder cleanup after Uninstall.exe exits
                Process.Start(new ProcessStartInfo
                {
                    FileName = "cmd.exe",
                    Arguments = $"/c timeout /t 2 /nobreak >nul & rmdir /s /q \"{installDir}\"",
                    CreateNoWindow = true,
                    UseShellExecute = false
                });
            }

            MessageBox.Show("DirectMesh 及后台系统服务已成功卸载。", "卸载完成", MessageBoxButton.OK, MessageBoxImage.Information);
        }
        catch (Exception ex)
        {
            MessageBox.Show("卸载时发生错误：" + ex.Message, "卸载失败", MessageBoxButton.OK, MessageBoxImage.Error);
        }
    }

    private static void StopServiceAndProcesses()
    {
        RunHidden("sc.exe", $"stop \"{WinServiceName}\"", 8000);
        Thread.Sleep(500);
        foreach (var name in new[] { "DirectMesh", "directmesh-core" })
        {
            foreach (var p in Process.GetProcessesByName(name))
            {
                try
                {
                    p.Kill(entireProcessTree: true);
                    p.WaitForExit(2000);
                }
                catch { }
            }
        }
        Thread.Sleep(300);
    }

    private static void ExtractPayload(string resourceName, string targetPath)
    {
        var asm = typeof(SetupLogic).Assembly;
        using var s = asm.GetManifestResourceStream(resourceName)
            ?? throw new FileNotFoundException($"安装包内置资源缺失：{resourceName}");
        using var fs = new FileStream(targetPath, FileMode.Create, FileAccess.Write, FileShare.None);
        s.CopyTo(fs);
    }

    private static void ConfigureWindowsService(bool enable, string exePath)
    {
        // Always clean up legacy scheduled task from <= v1.2.2
        RunHidden("schtasks.exe", $"/Delete /TN \"{AutoStartTaskName}\" /F", 4000);

        if (enable)
        {
            if (!File.Exists(exePath))
                throw new FileNotFoundException("未找到安装程序主文件：" + exePath);

            int code = RunHidden(exePath, "--install-service", 20000);
            if (code != 0)
            {
                throw new Exception("注册 Windows 系统服务失败（请以管理员身份运行安装程序）。");
            }
        }
        else
        {
            if (!string.IsNullOrWhiteSpace(exePath) && File.Exists(exePath))
            {
                RunHidden(exePath, "--uninstall-service", 15000);
            }
            RunHidden("sc.exe", $"stop \"{WinServiceName}\"", 6000);
            RunHidden("sc.exe", $"delete \"{WinServiceName}\"", 6000);
        }
    }

    private static int RunHidden(string fileName, string args, int timeoutMs)
    {
        try
        {
            using var p = Process.Start(new ProcessStartInfo
            {
                FileName = fileName,
                Arguments = args,
                UseShellExecute = false,
                CreateNoWindow = true
            });
            if (p == null) return -1;
            p.WaitForExit(timeoutMs);
            return p.ExitCode;
        }
        catch
        {
            return -1;
        }
    }

    private static void CreateShortcut(string lnkPath, string targetPath, string arguments, string workDir, string description)
    {
        var shellType = Type.GetTypeFromProgID("WScript.Shell");
        if (shellType == null) return;
        dynamic? shell = Activator.CreateInstance(shellType);
        if (shell == null) return;
        dynamic sc = shell.CreateShortcut(lnkPath);
        sc.TargetPath = targetPath;
        sc.Arguments = arguments;
        sc.WorkingDirectory = workDir;
        sc.Description = description;
        sc.IconLocation = targetPath + ",0";
        sc.Save();
    }
}
