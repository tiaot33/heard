; Heard Desktop per-user Windows installer (no UAC / no admin privileges required).
; Invoked by apps/desktop/scripts/package-windows.ps1 via ISCC.exe.

#ifndef AppVersion
  #error "AppVersion must be passed via /DAppVersion=X.Y.Z"
#endif
#ifndef SourceDir
  #error "SourceDir must be passed via /DSourceDir=<path>"
#endif
#ifndef OutputDir
  #error "OutputDir must be passed via /DOutputDir=<path>"
#endif
#ifndef OutputBaseFilename
  #define OutputBaseFilename "Heard-" + AppVersion + "-windows-x64-setup"
#endif
#ifndef ArchTag
  #define ArchTag "x64"
#endif
#ifndef IconPath
  #define IconPath "..\assets\heard.ico"
#endif

[Setup]
; Fixed GUID so upgrades cleanly replace previous installations without duplicate uninstall entries.
AppId={{9A7E4C52-6F1D-4D3E-8B92-3E4F8A1C2D60}
AppName=Heard
AppVersion={#AppVersion}
AppVerName=Heard {#AppVersion}
AppPublisher=Heard
AppPublisherURL=https://github.com/tiaot33/heard
AppSupportURL=https://github.com/tiaot33/heard/issues
AppUpdatesURL=https://github.com/tiaot33/heard/releases
; Per-user install into %LOCALAPPDATA%\Programs\Heard — zero UAC prompt.
PrivilegesRequired=lowest
DefaultDirName={autopf}\Heard
DefaultGroupName=Heard
DisableProgramGroupPage=yes
; Windows 10 22H2 (19045) or Windows 11.
MinVersion=10.0.19045
#if ArchTag == "arm64"
ArchitecturesAllowed=arm64
ArchitecturesInstallIn64BitMode=arm64
#elif VER >= 0x06030000
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
#else
ArchitecturesAllowed=x64
ArchitecturesInstallIn64BitMode=x64
#endif
OutputDir={#OutputDir}
OutputBaseFilename={#OutputBaseFilename}
Compression=lzma2/ultra64
SolidCompression=yes
WizardStyle=modern
CloseApplications=yes
CloseApplicationsFilter=*.exe
RestartApplications=no
UninstallDisplayName=Heard
UninstallDisplayIcon={app}\heard-desktop.exe
SetupIconFile={#IconPath}

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"; Flags: unchecked
Name: "startup"; Description: "Start Heard automatically when signing in to Windows"; GroupDescription: "Startup:"; Flags: unchecked

[Files]
Source: "{#SourceDir}\heard-desktop.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\README.txt"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\Heard"; Filename: "{app}\heard-desktop.exe"
Name: "{autodesktop}\Heard"; Filename: "{app}\heard-desktop.exe"; Tasks: desktopicon

[Registry]
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "Heard"; ValueData: """{app}\heard-desktop.exe"""; Flags: uninsdeletevalue; Tasks: startup

[Run]
Filename: "{app}\heard-desktop.exe"; Description: "{cm:LaunchProgram,Heard}"; Flags: nowait postinstall skipifsilent
