using System.Windows;

namespace DirectMeshSetup;

public partial class MainWindow : Window
{
    public MainWindow()
    {
        InitializeComponent();
    }

    private void BtnCancel_Click(object sender, RoutedEventArgs e) => Close();

    private async void BtnInstall_Click(object sender, RoutedEventArgs e)
    {
        string installDir = TbInstallDir.Text.Trim();
        if (string.IsNullOrWhiteSpace(installDir))
        {
            MessageBox.Show("请输入有效的安装目录。", "提示", MessageBoxButton.OK, MessageBoxImage.Warning);
            return;
        }

        bool mkDesktop = CbDesktop.IsChecked == true;
        bool mkStart = CbStartMenu.IsChecked == true;
        bool autoStart = CbAutoStart.IsChecked == true;
        bool launchNow = CbLaunchNow.IsChecked == true;

        BtnInstall.IsEnabled = false;
        BtnCancel.IsEnabled = false;
        Progress.Visibility = Visibility.Visible;

        try
        {
            await Task.Run(() => SetupLogic.Install(installDir, mkDesktop, mkStart, autoStart, (pct, msg) =>
            {
                Dispatcher.Invoke(() =>
                {
                    Progress.Value = pct;
                    TxtStatus.Text = msg;
                });
            }));

            Progress.Value = 100;
            TxtStatus.Text = "安装成功！DirectMesh 已就绪。";
            MessageBox.Show(
                $"DirectMesh 已成功安装到：\n{installDir}\n\n" +
                (autoStart ? "✔ 已启用 Windows 开机自动启动（静默托盘运行）\n" : "") +
                "★ 本软件完全免费 可以自由复制传播，版权归原作者所有\n联系邮箱：wpsxy800@gmail.com",
                "安装完成",
                MessageBoxButton.OK,
                MessageBoxImage.Information);

            if (launchNow)
            {
                SetupLogic.LaunchInstalledApp(installDir);
            }
            Close();
        }
        catch (Exception ex)
        {
            TxtStatus.Text = "安装失败：" + ex.Message;
            MessageBox.Show("安装过程中发生错误：\n" + ex.Message, "安装失败", MessageBoxButton.OK, MessageBoxImage.Error);
            BtnInstall.IsEnabled = true;
            BtnCancel.IsEnabled = true;
        }
    }
}
