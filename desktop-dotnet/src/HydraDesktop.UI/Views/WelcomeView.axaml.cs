using Avalonia.Controls;
using Avalonia.Interactivity;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;

namespace HydraDesktop.UI.Views;

public partial class WelcomeView : UserControl
{
    private readonly Action<string> _openTab;

    public WelcomeView(AuthSession session, CameraRegisterService registerService, Action<string> openTab)
    {
        _openTab = openTab;
        InitializeComponent();
        OpLabel.Text = session.Username;
        ModeLabel.Text = session.StorageMode;
        CamCountLabel.Text = registerService.ListCameras().Count.ToString();
    }

    private void OnGoCameras(object? sender, RoutedEventArgs e) => _openTab("cameras");
    private void OnGoMosaic(object? sender, RoutedEventArgs e) => _openTab("mosaic");
    private void OnGoServer(object? sender, RoutedEventArgs e) => _openTab("server");
}
