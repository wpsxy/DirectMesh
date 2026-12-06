using System.Windows;

namespace DirectMeshSetup;

public partial class App : Application
{
    protected override void OnStartup(StartupEventArgs e)
    {
        base.OnStartup(e);
        bool uninstall = e.Args.Any(a => a.Equals("--uninstall", StringComparison.OrdinalIgnoreCase));
        if (uninstall)
        {
            SetupLogic.RunInteractiveUninstall();
            Shutdown();
            return;
        }
        var win = new MainWindow();
        MainWindow = win;
        win.Show();
    }
}
