using System.Threading;
using System.Windows;

namespace DirectMeshGui;

public partial class App : System.Windows.Application
{
    private Mutex? _singleInstanceMutex;

    protected override void OnStartup(StartupEventArgs e)
    {
        base.OnStartup(e);

        // Silent service management CLI flags (used by installer/uninstaller & scripts)
        if (e.Args.Any(a => a.Equals("--install-service", StringComparison.OrdinalIgnoreCase)))
        {
            try
            {
                AutoStartHelper.InstallAndStartService(CoreBridge.ExtractRuntimeTo);
                Environment.Exit(0);
            }
            catch (Exception ex)
            {
                Console.Error.WriteLine(ex.Message);
                Environment.Exit(1);
            }
            return;
        }
        if (e.Args.Any(a => a.Equals("--uninstall-service", StringComparison.OrdinalIgnoreCase)))
        {
            try
            {
                AutoStartHelper.StopAndUninstallService();
                Environment.Exit(0);
            }
            catch (Exception ex)
            {
                Console.Error.WriteLine(ex.Message);
                Environment.Exit(1);
            }
            return;
        }

        _singleInstanceMutex = new Mutex(true, "Global\\DirectMesh_Windows_GUI_SingleInstance", out bool createdNew);
        if (!createdNew)
        {
            System.Windows.MessageBox.Show(
                "DirectMesh 已在运行中，请检查右下角系统托盘图标。",
                "DirectMesh",
                MessageBoxButton.OK,
                MessageBoxImage.Information);
            Shutdown();
            return;
        }

        bool startMinimized = e.Args.Any(a => a.Equals("--minimized", StringComparison.OrdinalIgnoreCase));
        var win = new MainWindow(startMinimized);
        MainWindow = win;
        if (!startMinimized)
        {
            win.Show();
        }
    }

    protected override void OnExit(ExitEventArgs e)
    {
        _singleInstanceMutex?.ReleaseMutex();
        _singleInstanceMutex?.Dispose();
        base.OnExit(e);
    }
}
