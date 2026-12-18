using Avalonia.Controls;
using Avalonia.Interactivity;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;

namespace HydraDesktop.UI.Views;

public partial class ServerConfigView : UserControl
{
    private readonly AuthLoginService _authService;

    public ServerConfigView(AuthLoginService authService)
    {
        _authService = authService;
        InitializeComponent();
        var cfg = _authService.LoadCloudConfig();
        UrlInput.Text = cfg.ServerUrl;
        UserInput.Text = cfg.ApiUser;
        TokenInput.Text = cfg.ApiToken;
    }

    private void OnSaveClick(object? sender, RoutedEventArgs e)
    {
        try
        {
            var cfg = new CloudServerConfig(
                UrlInput.Text ?? string.Empty,
                UserInput.Text ?? string.Empty,
                TokenInput.Text ?? string.Empty);
            _authService.SaveCloudConfig(cfg);
            FeedbackLabel.Text = "CONFIGURACAO SALVA NO SQLITE WAL";
        }
        catch (Exception ex)
        {
            FeedbackLabel.Text = ex.Message;
        }
    }
}
