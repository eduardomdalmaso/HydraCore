using HydraDesktop.Application.Services;
using HydraDesktop.Domain;
using HydraDesktop.Infrastructure.Persistence;
using Xunit;

namespace HydraDesktop.Domain.Tests;

public class CameraAndAuthTests
{
    [Fact]
    public void Validates_Local_Credentials_And_Rejects_Empty()
    {
        var valid = new AuthCredentials(" admin ", "admin").Validate();
        Assert.Equal("admin", valid.Username);
        Assert.Throws<ArgumentException>(() => new AuthCredentials("", "admin").Validate());
        Assert.Throws<ArgumentException>(() => new AuthCredentials("admin", "").Validate());
    }

    [Fact]
    public void Selects_Substream_In_Grid_And_Main_In_Focus()
    {
        var cam = new CameraRegistration("cam_01", "Portaria", "rtsp://10.0.0.2/main", "rtsp://10.0.0.2/sub", 15, StreamProtocol.Rtsp);
        Assert.Equal(("rtsp://10.0.0.2/sub", "SUB"), cam.SelectUrlForProfile(isFocused: false));
        Assert.Equal(("rtsp://10.0.0.2/main", "MAIN"), cam.SelectUrlForProfile(isFocused: true));
    }

    [Fact]
    public void Sqlite_Wal_Crud_Create_Update_Delete_Works()
    {
        using var store = new SqliteLocalStore(":memory:");
        var service = new CameraRegisterService(store);
        var auth = new AuthLoginService(store);

        var sess = auth.Login(new AuthCredentials("admin", "admin"));
        Assert.Equal("admin", sess.Username);

        service.CreateCamera(new CameraRegistration("cam_01", "Entrada", "rtsp://10.0.0.2/main", "", 15, StreamProtocol.Rtsp));
        Assert.Single(service.ListCameras());

        service.UpdateCamera("cam_01", new CameraRegistration("cam_01_b", "Entrada Editada", "rtsp://10.0.0.2/main2", "rtsp://10.0.0.2/sub2", 20, StreamProtocol.Rtsp));
        var updated = Assert.Single(service.ListCameras());
        Assert.Equal("cam_01_b", updated.StreamId);
        Assert.Equal("Entrada Editada", updated.Name);

        service.DeleteCamera("cam_01_b");
        Assert.Empty(service.ListCameras());
    }
}
