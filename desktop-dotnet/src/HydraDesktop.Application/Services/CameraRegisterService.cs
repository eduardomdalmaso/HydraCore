using HydraDesktop.Application.Ports;
using HydraDesktop.Domain;

namespace HydraDesktop.Application.Services;

public sealed class CameraRegisterService(ICameraCatalogRepository catalog)
{
    public IReadOnlyList<CameraRegistration> ListCameras() => catalog.ListAll();

    public void CreateCamera(CameraRegistration cam) => catalog.Create(cam.Validate());

    public void UpdateCamera(string originalStreamId, CameraRegistration updated)
    {
        var origId = StreamProtocolRules.NormalizeStreamId(originalStreamId);
        catalog.Update(origId, updated.Validate());
    }

    public void DeleteCamera(string streamId)
    {
        var id = StreamProtocolRules.NormalizeStreamId(streamId);
        catalog.Delete(id);
    }

    public string RegisterRtmp(string streamId, string name, string rtmpHost, string? originalStreamId = null)
    {
        var cleanId = StreamProtocolRules.NormalizeStreamId(streamId);
        var host = (rtmpHost ?? string.Empty).Trim().TrimEnd('/');
        var url = host.StartsWith("rtmp://", StringComparison.OrdinalIgnoreCase)
            ? $"{host}/{cleanId}"
            : $"rtmp://{host}:1935/live/{cleanId}";

        var cam = new CameraRegistration(cleanId, name, url, string.Empty, 30.0, StreamProtocol.Rtmp).Validate();
        if (string.IsNullOrWhiteSpace(originalStreamId))
            catalog.Create(cam);
        else
            catalog.Update(StreamProtocolRules.NormalizeStreamId(originalStreamId), cam);

        return url;
    }

    public Task<IReadOnlyList<OnvifDeviceCandidate>> DiscoverOnvifAsync(CancellationToken ct = default) =>
        catalog.DiscoverOnvifAsync(ct);

    public Task<OnvifDeviceCandidate> ProbeOnvifAsync(string ipOrXAddr, string username, string password, CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(ipOrXAddr))
            throw new ArgumentException("Informe o IP ou XAddr ONVIF.");
        return catalog.ProbeOnvifAsync(ipOrXAddr.Trim(), username.Trim(), password, ct);
    }
}
