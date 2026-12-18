using HydraDesktop.Domain;

namespace HydraDesktop.Application.Ports;

public interface IAuthRepository
{
    AuthSession AuthenticateLocal(AuthCredentials creds);
    void SaveCloudConfig(CloudServerConfig config);
    CloudServerConfig LoadCloudConfig();
}
