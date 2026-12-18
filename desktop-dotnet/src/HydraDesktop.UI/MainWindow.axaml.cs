using Avalonia;
using Avalonia.Controls;
using Avalonia.Interactivity;
using Avalonia.Layout;
using Avalonia.Media;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;
using HydraDesktop.UI.Views;

namespace HydraDesktop.UI;

public partial class MainWindow : Window
{
    private readonly AuthLoginService _authService;
    private readonly CameraRegisterService _registerService;
    private readonly List<OpenTab> _tabs = [];
    private AuthSession? _session;
    private string? _activeTabKey;

    private sealed record OpenTab(string Key, string Title, Control View);

    public MainWindow(AuthLoginService authService, CameraRegisterService registerService)
    {
        _authService = authService;
        _registerService = registerService;
        InitializeComponent();
        ShowLogin();
    }

    private void ShowLogin()
    {
        CloseAllTabs();
        _session = null;
        TopBar.IsVisible = false;
        MainContentHost.Content = new LoginView(_authService, OnLoggedIn);
    }

    private void OnLoggedIn(AuthSession session)
    {
        _session = session;
        UserMenuLabel.Text = $"{session.Username}  ▼";
        StorageModeBadge.Text = session.StorageMode;
        TopBar.IsVisible = true;
        OpenOrFocusTab("welcome", "Boas-vindas", () => new WelcomeView(session, _registerService, OpenTabByKey));
    }

    private void OpenTabByKey(string key)
    {
        switch (key)
        {
            case "welcome" when _session is not null:
                OpenOrFocusTab("welcome", "Boas-vindas", () => new WelcomeView(_session, _registerService, OpenTabByKey));
                break;
            case "cameras":
                OpenOrFocusTab("cameras", "Cadastro de Cameras", () => new CameraRegisterView(_registerService));
                break;
            case "mosaic":
                OpenOrFocusTab("mosaic", "Mosaico", () => new MosaicView(_registerService));
                break;
            case "server":
                OpenOrFocusTab("server", "Servidor Cloud", () => new ServerConfigView(_authService));
                break;
        }
    }

    private void OpenOrFocusTab(string key, string title, Func<Control> factory)
    {
        var existing = _tabs.FirstOrDefault(t => t.Key == key);
        if (existing is null)
        {
            existing = new OpenTab(key, title, factory());
            _tabs.Add(existing);
        }
        _activeTabKey = key;
        MainContentHost.Content = existing.View;
        RebuildTabStrip();
    }

    private void CloseTab(string key)
    {
        var idx = _tabs.FindIndex(t => t.Key == key);
        if (idx < 0) return;

        if (_tabs[idx].View is IDisposable d) d.Dispose();
        _tabs.RemoveAt(idx);

        if (_activeTabKey == key)
        {
            var next = _tabs.LastOrDefault();
            _activeTabKey = next?.Key;
            MainContentHost.Content = next?.View;
        }
        RebuildTabStrip();
    }

    private void CloseAllTabs()
    {
        foreach (var t in _tabs)
        {
            if (t.View is IDisposable d) d.Dispose();
        }
        _tabs.Clear();
        _activeTabKey = null;
    }

    private void RebuildTabStrip()
    {
        TabsStrip.Children.Clear();
        foreach (var tab in _tabs)
        {
            var isActive = tab.Key == _activeTabKey;
            var border = new Border
            {
                Background = Brush.Parse(isActive ? "#ff5e3a" : "#07080c"),
                BorderBrush = Brush.Parse(isActive ? "#ff5e3a" : "#262a34"),
                BorderThickness = new Thickness(1),
                CornerRadius = new CornerRadius(3),
                Padding = new Thickness(10, 4)
            };

            var row = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };
            var selectBtn = new Button
            {
                Content = tab.Title,
                Background = Brushes.Transparent,
                BorderThickness = new Thickness(0),
                Padding = new Thickness(0),
                Foreground = Brushes.White,
                FontWeight = isActive ? FontWeight.SemiBold : FontWeight.Normal
            };
            selectBtn.Click += (_, _) =>
            {
                _activeTabKey = tab.Key;
                MainContentHost.Content = tab.View;
                RebuildTabStrip();
            };

            var closeBtn = new Button
            {
                Content = "×",
                Background = Brushes.Transparent,
                BorderThickness = new Thickness(0),
                Padding = new Thickness(4, 0),
                Foreground = Brushes.White,
                FontWeight = FontWeight.Bold
            };
            closeBtn.Click += (_, _) => CloseTab(tab.Key);

            row.Children.Add(selectBtn);
            row.Children.Add(closeBtn);
            border.Child = row;
            TabsStrip.Children.Add(border);
        }
    }

    private void OnOpenWelcome(object? sender, RoutedEventArgs e) => OpenTabByKey("welcome");
    private void OnOpenCameras(object? sender, RoutedEventArgs e) => OpenTabByKey("cameras");
    private void OnOpenMosaic(object? sender, RoutedEventArgs e) => OpenTabByKey("mosaic");
    private void OnOpenServer(object? sender, RoutedEventArgs e) => OpenTabByKey("server");
    private void OnLogout(object? sender, RoutedEventArgs e) => ShowLogin();
}
