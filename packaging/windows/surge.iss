[Setup]
AppId=SurgeDM.Surge
AppName=Surge
AppVersion={#SurgeVersion}
AppPublisher=SurgeDM
AppPublisherURL=https://github.com/SurgeDM/Surge
DefaultDirName={localappdata}\Programs\Surge
DisableWelcomePage=no
DisableDirPage=yes
DisableProgramGroupPage=yes
WizardImageFile=wizard-logo.png
WizardSmallImageFile=..\..\assets\logo.png
SetupIconFile=surge.ico
PrivilegesRequired=lowest
ChangesEnvironment=yes
CloseApplications=yes
CloseApplicationsFilter=surge.exe
RestartApplications=no
UninstallDisplayIcon={app}\surge.exe
OutputBaseFilename=Surge_{#SurgeVersion}_windows_setup

[Messages]
WelcomeLabel2=Surge is a terminal-based download manager. Queue downloads, pause and resume transfers, and track progress from your terminal.%n%nSetup will install Surge for your Windows account.

[Files]
Source: "{#PayloadDir}\amd64\surge.exe"; DestDir: "{app}"; Check: IsX64Compatible and not IsArm64; Flags: ignoreversion
Source: "{#PayloadDir}\arm64\surge.exe"; DestDir: "{app}"; Check: IsArm64; Flags: ignoreversion
Source: "{#PayloadDir}\386\surge.exe"; DestDir: "{app}"; Check: not IsX64Compatible and not IsArm64; Flags: ignoreversion
Source: "..\..\LICENSE"; DestDir: "{app}"; Flags: ignoreversion

[Tasks]
Name: addtopath; Description: "Add Surge to my PATH"
Name: desktopicon; Description: "Create a desktop shortcut"; Flags: unchecked

[Icons]
Name: "{userprograms}\Surge"; Filename: "{app}\surge.exe"; WorkingDir: "{userdocs}"; IconFilename: "{app}\surge.exe"; IconIndex: 0
Name: "{userdesktop}\Surge"; Filename: "{app}\surge.exe"; WorkingDir: "{userdocs}"; IconFilename: "{app}\surge.exe"; IconIndex: 0; Tasks: desktopicon

[Code]
const
  EnvironmentKey = 'Environment';
  InstallerKey = 'Software\SurgeDM\Surge\Setup';
  UpdatePIDPrefix = '/SURGEUPDATEPID=';
  SynchronizeAccess = $00100000;
  ErrorInvalidParameter = 87;
  WaitObjectSignaled = 0;

// Inno Setup 6 runs the installer as a 32-bit process on all architectures.
function OpenProcess(Access: Cardinal; InheritHandle: BOOL; ProcessID: Cardinal): Cardinal;
  external 'OpenProcess@kernel32.dll stdcall';
function WaitForSingleObject(Handle: Cardinal; Timeout: Cardinal): Cardinal;
  external 'WaitForSingleObject@kernel32.dll stdcall';
function CloseHandle(Handle: Cardinal): BOOL;
  external 'CloseHandle@kernel32.dll stdcall';

function InitializeSetup: Boolean;
var
  Index: Integer;
  Argument: String;
  ProcessID: Int64;
  ProcessHandle: Cardinal;
begin
  Result := True;
  for Index := 1 to ParamCount do
  begin
    Argument := ParamStr(Index);
    if not SameText(Copy(Argument, 1, Length(UpdatePIDPrefix)), UpdatePIDPrefix) then
      continue;
    ProcessID := StrToInt64Def(Copy(Argument, Length(UpdatePIDPrefix) + 1, Length(Argument)), 0);
    if (ProcessID <= 0) or (ProcessID > $FFFFFFFF) then
      RaiseException('Invalid Surge update process ID.');
    ProcessHandle := OpenProcess(SynchronizeAccess, False, ProcessID);
    if ProcessHandle = 0 then
    begin
      if DLLGetLastError <> ErrorInvalidParameter then
        RaiseException('Could not wait for Surge to close.');
      Exit;
    end;
    try
      Log('Waiting for Surge to exit before starting Setup.');
      if WaitForSingleObject(ProcessHandle, 30000) <> WaitObjectSignaled then
        RaiseException('Surge did not close. Close Surge and run Setup again.');
    finally
      CloseHandle(ProcessHandle);
    end;
    Exit;
  end;
end;

function RemovePathEntry(Directory: String; DeleteEmptyValue: Boolean): Boolean;
var
  CurrentPath, Entry: String;
  Index: Integer;
begin
  if not RegQueryStringValue(HKCU, EnvironmentKey, 'Path', CurrentPath) then
  begin
    Result := not RegValueExists(HKCU, EnvironmentKey, 'Path');
    Exit;
  end;
  CurrentPath := ';' + CurrentPath + ';';
  Entry := ';' + Directory + ';';
  Index := Pos(Uppercase(Entry), Uppercase(CurrentPath));
  if Index = 0 then
  begin
    Result := True;
    Exit;
  end;
  Delete(CurrentPath, Index, Length(Entry) - 1);
  CurrentPath := Copy(CurrentPath, 2, Length(CurrentPath) - 2);
  if DeleteEmptyValue and (CurrentPath = '') then
    Result := RegDeleteValue(HKCU, EnvironmentKey, 'Path')
  else
    Result := RegWriteStringValue(HKCU, EnvironmentKey, 'Path', CurrentPath);
end;

procedure AddToPath;
var
  OriginalPath, UpdatedPath, Directory: String;
  HadPath: Boolean;
begin
  Directory := ExpandConstant('{app}');
  HadPath := RegQueryStringValue(HKCU, EnvironmentKey, 'Path', OriginalPath);
  if not HadPath and RegValueExists(HKCU, EnvironmentKey, 'Path') then
    RaiseException('Could not read your user PATH.');
  if Pos(';' + Uppercase(Directory) + ';', ';' + Uppercase(OriginalPath) + ';') > 0 then
    exit;
  UpdatedPath := Directory;
  if OriginalPath <> '' then
    UpdatedPath := OriginalPath + ';' + Directory;
  if not RegWriteStringValue(HKCU, EnvironmentKey, 'Path', UpdatedPath) then
    RaiseException('Could not add Surge to your user PATH.');
  if not RegWriteStringValue(HKCU, InstallerKey, 'PathEntry', Directory) then
  begin
    if not RemovePathEntry(Directory, not HadPath) then
      RaiseException('Could not save the Surge Setup registry settings or remove Surge from your user PATH.');
    RaiseException('Could not save the Surge Setup registry settings.');
  end;
end;

procedure RemoveFromPath;
var
  Directory: String;
begin
  if not RegQueryStringValue(HKCU, InstallerKey, 'PathEntry', Directory) then
    exit;
  if not RemovePathEntry(Directory, False) then
    RaiseException('Could not remove Surge from your user PATH.');
  RegDeleteValue(HKCU, InstallerKey, 'PathEntry');
  RegDeleteKeyIfEmpty(HKCU, InstallerKey);
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep <> ssPostInstall then
    exit;
  if WizardIsTaskSelected('addtopath') then
    AddToPath
  else
    RemoveFromPath;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usPostUninstall then
    RemoveFromPath;
end;
