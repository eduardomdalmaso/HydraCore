namespace HydraDesktop.Domain;

public enum MosaicGrid
{
    Grid1x1 = 1,
    Grid2x2 = 2,
    Grid3x3 = 3,
    Grid4x4 = 4
}

public static class MosaicLayout
{
    public static int MaxTiles(MosaicGrid grid) => (int)grid * (int)grid;

    public static IReadOnlyList<CameraRegistration> VisibleCameras(
        IReadOnlyList<CameraRegistration> cameras,
        MosaicGrid grid,
        string? focusedStreamId)
    {
        if (!string.IsNullOrWhiteSpace(focusedStreamId))
            return cameras.Where(c => c.StreamId == focusedStreamId).Take(1).ToList();

        return cameras.Take(MaxTiles(grid)).ToList();
    }
}
