using System.ComponentModel;
using System.Drawing;
using System.Drawing.Drawing2D;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Input;
using System.Windows.Media;
using System.Windows.Threading;
using Brushes = System.Windows.Media.Brushes;
using Color = System.Windows.Media.Color;
using Forms = System.Windows.Forms;

namespace DirectMeshGui;

public partial class MainWindow : Window
{
    private readonly CoreBridge _core = new();
    private readonly DispatcherTimer _pollTimer = new() { Interval = TimeSpan.FromMilliseconds(1200) };
    private readonly bool _startMinimized;
    private Forms.NotifyIcon? _trayIcon;
    private Forms.ToolStripMenuItem? _trayConnectItem;
    private Forms.ToolStripMenuItem? _trayVipItem;
    private Forms.ToolStripMenuItem? _trayExitItem;
    private Forms.ToolStripMenuItem? _trayStopServiceItem;
    private EngineStatusDto? _lastStatus;
    private bool _exiting = false;
    private bool _trayHintShown = false;
    private int _lastLogCount = 0;

    public MainWindow(bool startMinimized = false)
    {
        _startMinimized = startMinimized;
        InitializeComponent();
        TbDeviceName.Text = Environment.MachineName;
        CbAutoStart.IsChecked = AutoStartHelper.IsEnabled();
        SetupTrayIcon();
        _pollTimer.Tick += async (_, _) => await RefreshStatusAsync();

        if (_startMinimized)
        {
            _ = InitCoreAsync();
        }
        else
        {
            Loaded += async (_, _) => await InitCoreAsync();
        }
    }

    private bool _initStarted = false;

    private async Task InitCoreAsync()
    {
        if (_initStarted) return;
        _initStarted = true;
        try
        {
            await _core.StartAsync();
            Dispatcher.Invoke(() =>
            {
                LoadingPanel.Visibility = Visibility.Collapsed;
                UpdateServiceModeIndicator();
            });
            var st = await _core.GetStatusAsync();
            if (st != null)
            {
                Dispatcher.Invoke(() =>
                {
                    if (!string.IsNullOrWhiteSpace(st.DeviceName)) TbDeviceName.Text = st.DeviceName;
                    RenderStatus(st);
                });
                if (st.LoggedIn && !st.Connected)
                {
                    try
                    {
                        var connected = await _core.ConnectAsync();
                        Dispatcher.Invoke(() => RenderStatus(connected));
                    }
                    catch { }
                }
            }
            Dispatcher.Invoke(() => _pollTimer.Start());
        }
        catch (Exception ex)
        {
            Dispatcher.Invoke(() =>
            {
                TxtLoadingTitle.Text = "核心引擎启动失败";
                TxtLoadingTitle.Foreground = new SolidColorBrush(Color.FromRgb(248, 113, 113));
                TxtLoadingSub.Text = ex.Message;
            });
        }
    }

    private void SetupTrayIcon()
    {
        var menu = new Forms.ContextMenuStrip();
        menu.Items.Add("打开 DirectMesh 主界面", null, (_, _) => RestoreFromTray());
        _trayVipItem = new Forms.ToolStripMenuItem("虚拟 IP：未分配", null, (_, _) => CopyVip());
        menu.Items.Add(_trayVipItem);
        menu.Items.Add(new Forms.ToolStripSeparator());
        _trayConnectItem = new Forms.ToolStripMenuItem("启动组网", null, async (_, _) => await ToggleConnectAsync());
        menu.Items.Add(_trayConnectItem);
        menu.Items.Add("简介与使用说明", null, (_, _) => Dispatcher.Invoke(ShowAboutDialog));
        menu.Items.Add(new Forms.ToolStripSeparator());
        _trayExitItem = new Forms.ToolStripMenuItem("彻底退出 DirectMesh", null, (_, _) => ExitApplication(stopBackgroundService: false));
        menu.Items.Add(_trayExitItem);
        _trayStopServiceItem = new Forms.ToolStripMenuItem("停止后台系统服务并退出", null, (_, _) => ExitApplication(stopBackgroundService: true))
        {
            Visible = false
        };
        menu.Items.Add(_trayStopServiceItem);

        _trayIcon = new Forms.NotifyIcon
        {
            Text = "DirectMesh 纯直连虚拟组网（完全免费）",
            Icon = CreateTrayIcon(),
            ContextMenuStrip = menu,
            Visible = true
        };
        _trayIcon.DoubleClick += (_, _) => RestoreFromTray();
    }

    private static Icon CreateTrayIcon()
    {
        using var bmp = new Bitmap(64, 64);
        using var g = Graphics.FromImage(bmp);
        g.SmoothingMode = SmoothingMode.AntiAlias;
        using var bg = new System.Drawing.Drawing2D.LinearGradientBrush(
            new Rectangle(0, 0, 64, 64),
            System.Drawing.Color.FromArgb(14, 165, 233),
            System.Drawing.Color.FromArgb(99, 102, 241),
            45f);
        g.FillEllipse(bg, 2, 2, 60, 60);
        using var font = new Font("Segoe UI", 22, System.Drawing.FontStyle.Bold, GraphicsUnit.Pixel);
        var sz = g.MeasureString("DM", font);
        g.DrawString("DM", font, System.Drawing.Brushes.White, (64 - sz.Width) / 2f, (64 - sz.Height) / 2f);
        return System.Drawing.Icon.FromHandle(bmp.GetHicon());
    }

    private void RestoreFromTray()
    {
        Dispatcher.Invoke(() =>
        {
            Show();
            WindowState = WindowState.Normal;
            Activate();
            Topmost = true;
            Topmost = false;
        });
    }

    private void MinimizeToTray()
    {
        Hide();
        if (!_trayHintShown && _trayIcon != null)
        {
            _trayHintShown = true;
            _trayIcon.ShowBalloonTip(2500, "DirectMesh 正在后台运行", "双击托盘图标可重新打开界面，右键可彻底退出。", Forms.ToolTipIcon.Info);
        }
    }

    protected override void OnClosing(CancelEventArgs e)
    {
        if (!_exiting)
        {
            e.Cancel = true;
            MinimizeToTray();
            return;
        }
        base.OnClosing(e);
    }

    private void UpdateServiceModeIndicator()
    {
        bool svcMode = _core.IsServiceMode || (_lastStatus?.ServiceMode == true);
        CbAutoStart.IsChecked = AutoStartHelper.IsServiceInstalled();
        if (svcMode)
        {
            TxtModeBadge.Text = "● 系统服务运行中（未登录可组网）";
            TxtModeBadge.Foreground = new SolidColorBrush(Color.FromRgb(74, 222, 128));
            ModeBadgeBorder.Background = new SolidColorBrush(Color.FromRgb(12, 45, 32));
            ModeBadgeBorder.BorderBrush = new SolidColorBrush(Color.FromRgb(34, 197, 94));
            if (_trayExitItem != null) _trayExitItem.Text = "关闭界面（后台服务保持组网）";
            if (_trayStopServiceItem != null) _trayStopServiceItem.Visible = true;
        }
        else
        {
            TxtModeBadge.Text = "● 本地进程模式";
            TxtModeBadge.Foreground = new SolidColorBrush(Color.FromRgb(148, 163, 184));
            ModeBadgeBorder.Background = new SolidColorBrush(Color.FromRgb(30, 41, 59));
            ModeBadgeBorder.BorderBrush = new SolidColorBrush(Color.FromRgb(51, 65, 85));
            if (_trayExitItem != null) _trayExitItem.Text = "彻底退出 DirectMesh";
            if (_trayStopServiceItem != null) _trayStopServiceItem.Visible = false;
        }
    }

    private void ExitApplication(bool stopBackgroundService = false)
    {
        _exiting = true;
        _pollTimer.Stop();
        if (_trayIcon != null)
        {
            _trayIcon.Visible = false;
            _trayIcon.Dispose();
            _trayIcon = null;
        }
        _core.Shutdown(stopBackgroundService);
        _core.Dispose();
        System.Windows.Application.Current.Shutdown();
    }

    private async Task RefreshStatusAsync()
    {
        if (!_core.IsRunning) return;
        try
        {
            var st = await _core.GetStatusAsync();
            if (st != null) RenderStatus(st);
        }
        catch { }
    }

    private void RenderStatus(EngineStatusDto s)
    {
        _lastStatus = s;
        UpdateServiceModeIndicator();

        if (!s.LoggedIn)
        {
            AuthPanel.Visibility = Visibility.Visible;
            DashboardPanel.Visibility = Visibility.Collapsed;
            BtnConnectToggle.Visibility = Visibility.Collapsed;
            BtnLogout.Visibility = Visibility.Collapsed;
            BannerBox.Visibility = Visibility.Collapsed;
            if (_trayVipItem != null) _trayVipItem.Text = "虚拟 IP：未登录";
            if (_trayConnectItem != null) _trayConnectItem.Enabled = false;
        }
        else
        {
            AuthPanel.Visibility = Visibility.Collapsed;
            DashboardPanel.Visibility = Visibility.Visible;
            BtnConnectToggle.Visibility = Visibility.Visible;
            BtnLogout.Visibility = Visibility.Visible;

            if (s.Connected)
            {
                BtnConnectToggle.Content = "断开组网";
                BtnConnectToggle.Style = (Style)FindResource("DangerBtn");
                if (_trayConnectItem != null) { _trayConnectItem.Enabled = true; _trayConnectItem.Text = "断开组网"; }
            }
            else
            {
                BtnConnectToggle.Content = "启动组网";
                BtnConnectToggle.Style = (Style)FindResource("OkBtn");
                if (_trayConnectItem != null) { _trayConnectItem.Enabled = true; _trayConnectItem.Text = "启动组网"; }
            }

            if (s.Connected && !s.TunActive && !string.IsNullOrWhiteSpace(s.TunError))
            {
                BannerBox.Visibility = Visibility.Visible;
                TxtBanner.Text = "⚠ 虚拟网卡未启动（请以管理员身份运行 DirectMesh.exe）：" + s.TunError;
            }
            else
            {
                BannerBox.Visibility = Visibility.Collapsed;
            }

            TxtVip.Text = string.IsNullOrWhiteSpace(s.VirtualIP) ? "-" : s.VirtualIP;
            TxtAcct.Text = $"{s.Username} / {s.DeviceName}";
            TxtTunState.Text = s.TunActive ? "TUN 就绪" : "TUN 未启";
            TxtTunState.Foreground = new SolidColorBrush(s.TunActive ? Color.FromRgb(74, 222, 128) : Color.FromRgb(251, 191, 36));
            TxtWsState.Text = s.WSConnected ? "信令在线" : "信令离线";
            TxtWsState.Foreground = new SolidColorBrush(s.WSConnected ? Color.FromRgb(74, 222, 128) : Color.FromRgb(248, 113, 113));

            var natLabel = s.Endpoints?.NATType switch
            {
                "cone" => "锥形NAT",
                "symmetric" => $"对称NAT(Δ{s.Endpoints.NATPortDelta})",
                _ => "NAT探测中"
            };
            var pub4Str = string.IsNullOrWhiteSpace(s.Endpoints?.IPv4Public) ? "探测中..." : s.Endpoints.IPv4Public;
            TxtPub4.Text = $"{pub4Str} · {natLabel}";

            var v6 = s.Endpoints?.IPv6Endpoints;
            var v6Text = (v6 != null && v6.Count > 0) ? string.Join(", ", v6) : "无";
            var upnpText = string.IsNullOrWhiteSpace(s.Endpoints?.UPnPEndpoint)
                ? "未映射"
                : $"{s.Endpoints.UPnPEndpoint} ({(string.IsNullOrWhiteSpace(s.UPnPProto) ? "UPnP" : s.UPnPProto)})";
            var tcpText = string.IsNullOrWhiteSpace(s.Endpoints?.TCPPublic) ? "探测中" : s.Endpoints.TCPPublic;
            TxtPub6.Text = $"UPnP/NAT-PMP：{upnpText}  |  TCP公网：{tcpText}  |  公网 IPv6：{v6Text}";

            if (_trayVipItem != null)
                _trayVipItem.Text = $"复制虚拟 IP：{s.VirtualIP}";
            if (_trayIcon != null)
            {
                int connPeers = s.Peers.Count(p => p.State == "connected");
                _trayIcon.Text = $"DirectMesh ({s.VirtualIP}) - 已直连 {connPeers} 节点";
            }

            RenderPeers(s.Peers);
        }

        if (s.Logs != null && s.Logs.Count > 0)
        {
            var sb = new System.Text.StringBuilder();
            foreach (var l in s.Logs.TakeLast(80))
                sb.AppendLine($"[{l.Time}] [{l.Level}] {l.Msg}");
            var text = sb.ToString();
            if (TbLogs.Text != text)
            {
                TbLogs.Text = text;
                if (s.Logs.Count != _lastLogCount)
                {
                    _lastLogCount = s.Logs.Count;
                    TbLogs.ScrollToEnd();
                }
            }
        }
    }

    private void RenderPeers(List<PeerDto> peers)
    {
        PeersStack.Children.Clear();
        if (peers == null || peers.Count == 0)
        {
            TxtEmptyPeers.Visibility = Visibility.Visible;
            return;
        }
        TxtEmptyPeers.Visibility = Visibility.Collapsed;

        foreach (var p in peers)
        {
            var card = new Border
            {
                Background = new SolidColorBrush(Color.FromRgb(15, 23, 42)),
                BorderBrush = new SolidColorBrush(Color.FromRgb(30, 41, 59)),
                BorderThickness = new Thickness(1),
                CornerRadius = new CornerRadius(12),
                Padding = new Thickness(14),
                Margin = new Thickness(0, 0, 0, 10)
            };

            var root = new StackPanel();

            var head = new DockPanel();
            var leftInfo = new StackPanel { Orientation = System.Windows.Controls.Orientation.Horizontal, VerticalAlignment = VerticalAlignment.Center };
            leftInfo.Children.Add(new TextBlock
            {
                Text = p.DeviceName,
                FontSize = 14.5,
                FontWeight = FontWeights.Bold,
                Foreground = Brushes.White,
                VerticalAlignment = VerticalAlignment.Center
            });
            leftInfo.Children.Add(new TextBlock
            {
                Text = $"  [{p.Platform.ToUpperInvariant()}]  ·  {p.VirtualIP}",
                FontSize = 12.5,
                FontFamily = new System.Windows.Media.FontFamily("Consolas, Microsoft YaHei UI"),
                Foreground = new SolidColorBrush(Color.FromRgb(148, 163, 184)),
                VerticalAlignment = VerticalAlignment.Center,
                Margin = new Thickness(0, 0, 10, 0)
            });
            leftInfo.Children.Add(BuildModeBadge(p));
            head.Children.Add(leftInfo);

            var rightBtns = new StackPanel
            {
                Orientation = System.Windows.Controls.Orientation.Horizontal,
                HorizontalAlignment = System.Windows.HorizontalAlignment.Right,
                VerticalAlignment = VerticalAlignment.Center
            };
            DockPanel.SetDock(rightBtns, Dock.Right);

            rightBtns.Children.Add(new TextBlock
            {
                Text = $"TX {FmtBytes(p.TxBytes)} / RX {FmtBytes(p.RxBytes)}",
                FontSize = 11.5,
                Foreground = new SolidColorBrush(Color.FromRgb(148, 163, 184)),
                VerticalAlignment = VerticalAlignment.Center,
                Margin = new Thickness(0, 0, 10, 0)
            });

            var copyBtn = new System.Windows.Controls.Button
            {
                Content = "复制IP",
                Style = (Style)FindResource("SecBtn"),
                Padding = new Thickness(9, 4, 9, 4),
                FontSize = 11.5,
                Margin = new Thickness(0, 0, 6, 0)
            };
            string peerIp = p.VirtualIP;
            copyBtn.Click += (_, _) => System.Windows.Clipboard.SetText(peerIp);
            rightBtns.Children.Add(copyBtn);

            if (p.Online)
            {
                var retryBtn = new System.Windows.Controls.Button
                {
                    Content = "重试直连",
                    Style = (Style)FindResource("SecBtn"),
                    Padding = new Thickness(10, 4, 10, 4),
                    FontSize = 11.5,
                    Margin = new Thickness(0, 0, 6, 0)
                };
                string peerId = p.DeviceID;
                retryBtn.Click += async (_, _) =>
                {
                    try { await _core.RetryPeerAsync(peerId); await RefreshStatusAsync(); }
                    catch (Exception ex) { System.Windows.MessageBox.Show(ex.Message, "重试失败"); }
                };
                rightBtns.Children.Add(retryBtn);
            }

            if (p.State == "connected")
            {
                var pingBtn = new System.Windows.Controls.Button
                {
                    Content = "Ping 测试",
                    Style = (Style)FindResource("ModernBtn"),
                    Padding = new Thickness(10, 4, 10, 4),
                    FontSize = 11.5
                };
                pingBtn.Click += async (_, _) =>
                {
                    pingBtn.IsEnabled = false;
                    pingBtn.Content = "Ping 中...";
                    try
                    {
                        var res = await _core.PingAsync(peerIp);
                        System.Windows.MessageBox.Show(res.Output, res.Ok ? $"Ping {peerIp} 成功" : $"Ping {peerIp} 失败",
                            MessageBoxButton.OK, res.Ok ? MessageBoxImage.Information : MessageBoxImage.Warning);
                    }
                    catch (Exception ex)
                    {
                        System.Windows.MessageBox.Show(ex.Message, "Ping 异常");
                    }
                    finally
                    {
                        pingBtn.IsEnabled = true;
                        pingBtn.Content = "Ping 测试";
                    }
                };
                rightBtns.Children.Add(pingBtn);
            }

            head.Children.Add(rightBtns);
            root.Children.Add(head);

            if (!string.IsNullOrWhiteSpace(p.FailReason))
            {
                root.Children.Add(new Border
                {
                    Background = new SolidColorBrush(Color.FromArgb(40, 239, 68, 68)),
                    BorderBrush = new SolidColorBrush(Color.FromArgb(110, 239, 68, 68)),
                    BorderThickness = new Thickness(1),
                    CornerRadius = new CornerRadius(8),
                    Padding = new Thickness(10, 6, 10, 6),
                    Margin = new Thickness(0, 8, 0, 0),
                    Child = new TextBlock
                    {
                        Text = "✖ " + p.FailReason,
                        Foreground = new SolidColorBrush(Color.FromRgb(252, 165, 165)),
                        FontSize = 12,
                        TextWrapping = TextWrapping.Wrap
                    }
                });
            }

            if (p.Online)
            {
                var diagGrid = new System.Windows.Controls.Primitives.UniformGrid
                {
                    Columns = 3,
                    Rows = 2,
                    Margin = new Thickness(0, 10, 0, 0)
                };
                diagGrid.Children.Add(BuildDiagBox("1. IPv6 直连", p.Diag.IPv6, new Thickness(0, 0, 6, 6)));
                diagGrid.Children.Add(BuildDiagBox("2. UPnP/NAT-PMP", p.Diag.UPnP, new Thickness(3, 0, 3, 6)));
                diagGrid.Children.Add(BuildDiagBox("3. UDP P2P 打洞", p.Diag.UDPP2P, new Thickness(6, 0, 0, 6)));
                diagGrid.Children.Add(BuildDiagBox("4. 对称NAT预测/生日", p.Diag.SymNAT, new Thickness(0, 0, 6, 0)));
                diagGrid.Children.Add(BuildDiagBox("5. TCP P2P 打洞", p.Diag.TCPP2P, new Thickness(3, 0, 3, 0)));
                diagGrid.Children.Add(BuildDiagBox("6. WebRTC 直连", p.Diag.WebRTC, new Thickness(6, 0, 0, 0)));
                root.Children.Add(diagGrid);
            }

            card.Child = root;
            PeersStack.Children.Add(card);
        }
    }

    private static Border BuildModeBadge(PeerDto p)
    {
        string text;
        Color bg, fg;
        if (!p.Online || p.State == "offline")
        {
            text = "离线";
            bg = Color.FromArgb(45, 148, 163, 184); fg = Color.FromRgb(148, 163, 184);
        }
        else if (p.State == "connecting")
        {
            text = "6路直连竞速中...";
            bg = Color.FromArgb(50, 245, 158, 11); fg = Color.FromRgb(251, 191, 36);
        }
        else if (p.State == "failed")
        {
            text = "连接失败（6路直连均不可达）";
            bg = Color.FromArgb(55, 239, 68, 68); fg = Color.FromRgb(248, 113, 113);
        }
        else if (p.ActiveMode == "ipv6")
        {
            text = $"1. IPv6 直连 · {p.RTTMs}ms";
            bg = Color.FromArgb(50, 34, 197, 94); fg = Color.FromRgb(74, 222, 128);
        }
        else if (p.ActiveMode == "upnp")
        {
            text = $"2. UPnP/NAT-PMP 直连 · {p.RTTMs}ms";
            bg = Color.FromArgb(50, 16, 185, 129); fg = Color.FromRgb(52, 211, 153);
        }
        else if (p.ActiveMode == "udp_p2p")
        {
            text = $"3. UDP P2P 直连 · {p.RTTMs}ms";
            bg = Color.FromArgb(50, 56, 189, 248); fg = Color.FromRgb(56, 189, 248);
        }
        else if (p.ActiveMode == "sym_nat")
        {
            text = $"4. 对称NAT预测/生日打洞 · {p.RTTMs}ms";
            bg = Color.FromArgb(55, 249, 115, 22); fg = Color.FromRgb(251, 146, 60);
        }
        else if (p.ActiveMode == "tcp_p2p")
        {
            text = $"5. TCP P2P 直连 · {p.RTTMs}ms";
            bg = Color.FromArgb(55, 236, 72, 153); fg = Color.FromRgb(244, 114, 182);
        }
        else if (p.ActiveMode == "webrtc")
        {
            text = $"6. WebRTC 直连 · {p.RTTMs}ms";
            bg = Color.FromArgb(55, 167, 139, 250); fg = Color.FromRgb(196, 181, 253);
        }
        else
        {
            text = p.State;
            bg = Color.FromArgb(45, 148, 163, 184); fg = Color.FromRgb(148, 163, 184);
        }

        return new Border
        {
            Background = new SolidColorBrush(bg),
            CornerRadius = new CornerRadius(99),
            Padding = new Thickness(10, 3, 10, 3),
            Child = new TextBlock { Text = text, Foreground = new SolidColorBrush(fg), FontSize = 11.5, FontWeight = FontWeights.Bold }
        };
    }

    private static Border BuildDiagBox(string title, MethodDiagDto d, Thickness margin)
    {
        Color statusColor = d.Status switch
        {
            "ok" => Color.FromRgb(74, 222, 128),
            "probing" => Color.FromRgb(251, 191, 36),
            "failed" => Color.FromRgb(248, 113, 113),
            _ => Color.FromRgb(148, 163, 184)
        };
        var sp = new StackPanel();
        sp.Children.Add(new TextBlock
        {
            Text = $"{title}  [{d.Status}]",
            FontSize = 11.5,
            FontWeight = FontWeights.SemiBold,
            Foreground = new SolidColorBrush(statusColor),
            Margin = new Thickness(0, 0, 0, 3)
        });
        sp.Children.Add(new TextBlock
        {
            Text = string.IsNullOrWhiteSpace(d.Detail) ? "-" : d.Detail,
            FontSize = 11.5,
            Foreground = new SolidColorBrush(Color.FromRgb(203, 213, 225)),
            TextWrapping = TextWrapping.Wrap
        });
        return new Border
        {
            Background = new SolidColorBrush(Color.FromRgb(11, 18, 32)),
            BorderBrush = new SolidColorBrush(Color.FromRgb(30, 41, 59)),
            BorderThickness = new Thickness(1),
            CornerRadius = new CornerRadius(8),
            Padding = new Thickness(9, 7, 9, 7),
            Margin = margin,
            Child = sp
        };
    }

    private static string FmtBytes(ulong n)
    {
        string[] u = ["B", "KB", "MB", "GB"];
        double val = n;
        int i = 0;
        while (val >= 1024 && i < u.Length - 1) { val /= 1024; i++; }
        return $"{val:0.#} {u[i]}";
    }

    private async Task DoAuthAsync(string action)
    {
        TxtAuthErr.Text = "";
        BtnLogin.IsEnabled = false;
        BtnRegister.IsEnabled = false;
        try
        {
            // Empty serverUrl uses built-in hidden control & STUN service
            await _core.AuthAsync(
                action,
                "",
                TbUsername.Text.Trim(),
                PbPassword.Password,
                TbDeviceName.Text.Trim());
            var st = await _core.ConnectAsync();
            RenderStatus(st);
        }
        catch (Exception ex)
        {
            TxtAuthErr.Text = ex.Message;
        }
        finally
        {
            BtnLogin.IsEnabled = true;
            BtnRegister.IsEnabled = true;
        }
    }

    private async void BtnLogin_Click(object sender, RoutedEventArgs e) => await DoAuthAsync("login");
    private async void BtnRegister_Click(object sender, RoutedEventArgs e) => await DoAuthAsync("register");

    private async void PbPassword_KeyDown(object sender, System.Windows.Input.KeyEventArgs e)
    {
        if (e.Key == Key.Enter) await DoAuthAsync("login");
    }

    private async Task ToggleConnectAsync()
    {
        BtnConnectToggle.IsEnabled = false;
        try
        {
            var st = (_lastStatus?.Connected == true)
                ? await _core.DisconnectAsync()
                : await _core.ConnectAsync();
            RenderStatus(st);
        }
        catch (Exception ex)
        {
            System.Windows.MessageBox.Show(ex.Message, "操作失败", MessageBoxButton.OK, MessageBoxImage.Error);
        }
        finally
        {
            BtnConnectToggle.IsEnabled = true;
        }
    }

    private async void BtnConnectToggle_Click(object sender, RoutedEventArgs e) => await ToggleConnectAsync();

    private async void BtnLogout_Click(object sender, RoutedEventArgs e)
    {
        BtnLogout.IsEnabled = false;
        try
        {
            var st = await _core.LogoutAsync();
            PbPassword.Password = "";
            TxtAuthErr.Text = "";
            RenderStatus(st);
        }
        catch (Exception ex)
        {
            System.Windows.MessageBox.Show(ex.Message, "退出失败", MessageBoxButton.OK, MessageBoxImage.Error);
        }
        finally
        {
            BtnLogout.IsEnabled = true;
        }
    }

    private async void CbAutoStart_Click(object sender, RoutedEventArgs e)
    {
        bool want = CbAutoStart.IsChecked == true;
        CbAutoStart.IsEnabled = false;
        _pollTimer.Stop();
        try
        {
            if (want)
            {
                TxtModeBadge.Text = "正在注册并启动系统服务...";
                await _core.SwitchToServiceModeAsync();
                var st = await _core.GetStatusAsync();
                if (st != null) RenderStatus(st);
                System.Windows.MessageBox.Show(
                    "已成功注册并启动 Windows 系统服务（DirectMeshService）！\n\n" +
                    "• 电脑/服务器重启停在 Windows 登录界面、不登录系统账户也会自动后台组网；\n" +
                    "• 关闭或退出本图形界面后，后台服务仍会保持 10.1.16.x 组网在线；\n" +
                    "• 配置文件路径：C:\\ProgramData\\DirectMesh\\config.json。",
                    "系统服务已启用",
                    MessageBoxButton.OK,
                    MessageBoxImage.Information);
            }
            else
            {
                TxtModeBadge.Text = "正在停止并移除系统服务...";
                await _core.SwitchToLocalProcessModeAsync();
                var st = await _core.GetStatusAsync();
                if (st != null)
                {
                    RenderStatus(st);
                    if (st.LoggedIn && !st.Connected)
                    {
                        try { RenderStatus(await _core.ConnectAsync()); } catch { }
                    }
                }
                System.Windows.MessageBox.Show(
                    "已移除 Windows 系统服务并切回本地进程模式。",
                    "系统服务已关闭",
                    MessageBoxButton.OK,
                    MessageBoxImage.Information);
            }
        }
        catch (Exception ex)
        {
            CbAutoStart.IsChecked = AutoStartHelper.IsServiceInstalled();
            System.Windows.MessageBox.Show(ex.Message, "系统服务设置失败", MessageBoxButton.OK, MessageBoxImage.Warning);
        }
        finally
        {
            UpdateServiceModeIndicator();
            CbAutoStart.IsEnabled = true;
            _pollTimer.Start();
        }
    }

    private void BtnAbout_Click(object sender, RoutedEventArgs e) => ShowAboutDialog();

    private void ShowAboutDialog()
    {
        var dlg = new Window
        {
            Title = "关于 DirectMesh — 软件简介与使用说明",
            Width = 620,
            Height = 560,
            Owner = IsVisible ? this : null,
            WindowStartupLocation = WindowStartupLocation.CenterScreen,
            Background = new SolidColorBrush(Color.FromRgb(17, 24, 39)),
            Foreground = Brushes.White,
            FontFamily = new System.Windows.Media.FontFamily("Microsoft YaHei UI, Segoe UI"),
            ResizeMode = ResizeMode.NoResize
        };

        var root = new StackPanel { Margin = new Thickness(22) };

        root.Children.Add(new Border
        {
            Background = new SolidColorBrush(Color.FromArgb(60, 14, 165, 233)),
            BorderBrush = new SolidColorBrush(Color.FromRgb(56, 189, 248)),
            BorderThickness = new Thickness(1),
            CornerRadius = new CornerRadius(10),
            Padding = new Thickness(14, 10, 14, 10),
            Margin = new Thickness(0, 0, 0, 14),
            Child = new TextBlock
            {
                Text = "★ 本软件完全免费 可以自由复制传播，版权归原作者所有",
                FontSize = 14.5,
                FontWeight = FontWeights.Bold,
                Foreground = new SolidColorBrush(Color.FromRgb(125, 211, 252)),
                HorizontalAlignment = System.Windows.HorizontalAlignment.Center,
                TextWrapping = TextWrapping.Wrap
            }
        });

        var guideText =
            "【一、软件简介】\n" +
            "DirectMesh 是一款跨平台（Windows / Linux / Android）点对点虚拟组网工具（类 Tailscale），为同一账号下的所有设备自动分配 10.1.16.1 ~ 10.1.16.254 固定虚拟局域网 IP，端到端采用 X25519 + ChaCha20-Poly1305 加密。\n" +
            "本软件坚持“纯直连、零中继”原则，内置 6 路并发直连竞速引擎：\n" +
            "  1. IPv6 直连（最高优先）   2. UPnP / NAT-PMP 网关映射\n" +
            "  3. UDP P2P 标准打洞        4. 对称 NAT 端口预测 + 生日攻击\n" +
            "  5. TCP P2P 同时打开打洞    6. WebRTC DataChannel 直连（禁用中继）\n" +
            "若 6 种直连方式均无法打通，软件将明确宣告连接失败，绝不中转用户隐私流量。\n\n" +
            "【二、使用说明】\n" +
            "1. 首次使用点击“注册新账号”并绑定本机，自动获取 10.1.16.x 虚拟 IP。\n" +
            "2. 在其他 Windows、Linux 或 Android 设备上使用同一账号登录绑定。\n" +
            "3. 登录成功后自动开始 6 路直连竞速，连通后即可通过 10.1.16.x 互相访问远程桌面、SSH、文件共享、局域网游戏或内网服务。\n" +
            "4. 勾选右上角“系统服务自启(未登录可用)”后，核心进程将注册为 Windows 系统服务（DirectMeshService，LocalSystem 权限），电脑或服务器重启停在 Windows 登录界面、无需登录操作系统账户即可自动完成组网；关闭图形界面也不会中断组网。\n" +
            "5. 点击关闭按钮自动最小化至右下角系统托盘，右键托盘图标可快速启停、关闭界面或停止后台服务。\n\n" +
            "【三、联系与反馈】\n" +
            "联系邮箱：wpsxy800@gmail.com\n" +
            "版权声明：本软件完全免费 可以自由复制传播，版权归原作者所有。";

        root.Children.Add(new System.Windows.Controls.TextBox
        {
            Text = guideText,
            IsReadOnly = true,
            TextWrapping = TextWrapping.Wrap,
            Background = new SolidColorBrush(Color.FromRgb(15, 23, 42)),
            Foreground = new SolidColorBrush(Color.FromRgb(226, 232, 240)),
            BorderBrush = new SolidColorBrush(Color.FromRgb(30, 41, 59)),
            FontSize = 12.5,
            Height = 370,
            Padding = new Thickness(12),
            VerticalScrollBarVisibility = ScrollBarVisibility.Auto,
            VerticalContentAlignment = VerticalAlignment.Top
        });

        var btnRow = new StackPanel
        {
            Orientation = System.Windows.Controls.Orientation.Horizontal,
            HorizontalAlignment = System.Windows.HorizontalAlignment.Right,
            Margin = new Thickness(0, 14, 0, 0)
        };
        var copyMail = new System.Windows.Controls.Button
        {
            Content = "复制联系邮箱 (wpsxy800@gmail.com)",
            Style = (Style)FindResource("SecBtn"),
            Margin = new Thickness(0, 0, 10, 0)
        };
        copyMail.Click += (_, _) =>
        {
            System.Windows.Clipboard.SetText("wpsxy800@gmail.com");
            System.Windows.MessageBox.Show("已复制邮箱：wpsxy800@gmail.com", "DirectMesh", MessageBoxButton.OK, MessageBoxImage.Information);
        };
        var closeBtn = new System.Windows.Controls.Button
        {
            Content = "我知道了",
            Style = (Style)FindResource("ModernBtn")
        };
        closeBtn.Click += (_, _) => dlg.Close();
        btnRow.Children.Add(copyMail);
        btnRow.Children.Add(closeBtn);
        root.Children.Add(btnRow);

        dlg.Content = root;
        dlg.ShowDialog();
    }

    private void BtnMinimizeTray_Click(object sender, RoutedEventArgs e) => MinimizeToTray();

    private void BtnCopyVip_Click(object sender, RoutedEventArgs e) => CopyVip();

    private void CopyVip()
    {
        var vip = _lastStatus?.VirtualIP;
        if (!string.IsNullOrWhiteSpace(vip))
        {
            Dispatcher.Invoke(() => System.Windows.Clipboard.SetText(vip));
        }
    }
}
