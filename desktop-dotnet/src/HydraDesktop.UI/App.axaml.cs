using Avalonia.Controls.ApplicationLifetimes;
using Avalonia.Markup.Xaml;
using HydraDesktop.Application.Services;
using HydraDesktop.Infrastructure.Persistence;

namespace HydraDesktop.UI;

public partial class App : Avalonia.Application
{
    public override void Initialize() => AvaloniaXamlLoader.Load(this);

    public override void OnFrameworkInitializationCompleted()
    {
        if (ApplicationLifetime is IClassicDesktopStyleApplicationLifetime desktop)
        {
            var store = new SqliteLocalStore("hydra_desktop.db");
            var authService = new AuthLoginService(store);
            var registerService = new CameraRegisterService(store);
            desktop.MainWindow = new MainWindow(authService, registerService);
            desktop.Exit += (_, _) => store.Dispose();
        }
        base.OnFrameworkInitializationCompleted();
    }
}
