using Avalonia.Controls;
using Avalonia.Interactivity;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;

namespace HydraDesktop.UI.Views;

public partial class LoginView : UserControl
{
    private readonly AuthLoginService _authService;
    private readonly Action<AuthSession> _onSuccess;

    public LoginView(AuthLoginService authService, Action<AuthSession> onSuccess)
    {
        _authService = authService;
        _onSuccess = onSuccess;
        InitializeComponent();
    }

    private void OnLoginClick(object? sender, RoutedEventArgs e)
    {
        try
        {
            var creds = new AuthCredentials(UserInput.Text ?? string.Empty, PassInput.Text ?? string.Empty);
            var session = _authService.Login(creds);
            ErrorLabel.Text = string.Empty;
            _onSuccess(session);
        }
        catch (Exception ex)
        {
            ErrorLabel.Text = ex.Message;
        }
    }
}
