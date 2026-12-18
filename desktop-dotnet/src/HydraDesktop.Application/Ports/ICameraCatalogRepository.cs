using HydraDesktop.Domain;

namespace HydraDesktop.Application.Ports;

public interface ICameraCatalogRepository
{
    IReadOnlyList<CameraRegistration> ListAll();
    void Create(CameraRegistration camera);
    void Update(string originalStreamId, CameraRegistration updated);
    void Delete(string streamId);
    Task<IReadOnlyList<OnvifDeviceCandidate>> DiscoverOnvifAsync(CancellationToken ct = default);
    Task<OnvifDeviceCandidate> ProbeOnvifAsync(string ipOrXAddr, string username, string password, CancellationToken ct = default);
}
