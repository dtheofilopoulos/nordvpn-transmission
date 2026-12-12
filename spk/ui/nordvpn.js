// DSM window for NordVPN Transmission: an ExtJS app window that shows
// the settings page (index.html, served by DSM) in a frame. Since DSM 7.2 a
// plain "legacy" entry opens in a browser tab without the DSM session.
Ext.ns("SYNO.SDS.NordVPNTransmission");

Ext.define("SYNO.SDS.NordVPNTransmission.Instance", {
    extend: "SYNO.SDS.AppInstance",
    appWindowName: "SYNO.SDS.NordVPNTransmission.Window",
    constructor: function () {
        this.callParent(arguments);
    }
});

Ext.define("SYNO.SDS.NordVPNTransmission.Window", {
    extend: "SYNO.SDS.AppWindow",
    constructor: function (config) {
        var token = "";
        try { token = SYNO.SDS.Session.SynoToken || ""; } catch (e) {}
        var src = "/webman/3rdparty/NordVPNTransmission/index.html#t=" + encodeURIComponent(token);
        config = Ext.apply({
            resizable: true,
            maximizable: true,
            minimizable: true,
            // On a phone or a small window: fit the screen, opened full size.
            width: Math.min(780, Math.max(320, (window.innerWidth || 780) - 16)),
            height: Math.min(680, Math.max(300, (window.innerHeight || 680) - 60)),
            maximized: (window.innerWidth || 1000) < 820,
            minWidth: 320,
            minHeight: 300,
            layout: "fit",
            items: [{
                xtype: "box",
                autoEl: { tag: "iframe", src: src, frameborder: 0, style: "width:100%;height:100%;border:0;display:block" }
            }]
        }, config);
        this.callParent([config]);
    }
});
