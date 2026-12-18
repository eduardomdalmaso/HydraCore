namespace HydraDesktop.Domain;

public sealed record CameraRegistration(
    string StreamId,
    string Name,
    string SourceUrl,
    string SubstreamUrl,
    double IngestFps,
    StreamProtocol Protocol)
{
    public CameraRegistration Validate()
    {
        var id = StreamProtocolRules.NormalizeStreamId(StreamId);
        var mainUrl = StreamProtocolRules.ValidateStreamUrl(SourceUrl, allowEmpty: false);
        var subUrl = StreamProtocolRules.ValidateStreamUrl(SubstreamUrl, allowEmpty: true);

        if (IngestFps is < 1.0 or > 120.0)
            throw new ArgumentException("ingest_fps deve estar entre 1.0 e 120.0.");

        var cleanName = string.IsNullOrWhiteSpace(Name) ? id : Name.Trim();
        return new CameraRegistration(id, cleanName, mainUrl, subUrl, IngestFps, Protocol);
    }

    public (string Url, string Profile) SelectUrlForProfile(bool isFocused)
    {
        if (!isFocused && !string.IsNullOrWhiteSpace(SubstreamUrl))
            return (SubstreamUrl, "SUB");
        return (SourceUrl, "MAIN");
    }
}

public sealed record OnvifDeviceCandidate(
    string Ip,
    string Name,
    string Manufacturer,
    string XAddr,
    string RtspUrl,
    string SubstreamUrl);
