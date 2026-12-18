using HydraDesktop.Application.Ports;
using HydraDesktop.Domain;

namespace HydraDesktop.Application.Services;

public sealed class AuthLoginService(IAuthRepository authRepo)
{
    public AuthSession Login(AuthCredentials creds) => authRepo.AuthenticateLocal(creds.Validate());

    public void SaveCloudConfig(CloudServerConfig config) => authRepo.SaveCloudConfig(config.Validate());

    public CloudServerConfig LoadCloudConfig() => authRepo.LoadCloudConfig();
}
