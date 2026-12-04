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
Source: "terminal-profile.json"; Flags: dontcopy noencryption
Source: "set-terminal-font.ps1"; Flags: dontcopy noencryption
Source: "{#PayloadDir}\amd64\surge.exe"; DestDir: "{app}"; Check: IsX64Compatible and not IsArm64; Flags: ignoreversion
Source: "{#PayloadDir}\arm64\surge.exe"; DestDir: "{app}"; Check: IsArm64; Flags: ignoreversion
Source: "{#PayloadDir}\386\surge.exe"; DestDir: "{app}"; Check: not IsX64Compatible and not IsArm64; Flags: ignoreversion
Source: "..\..\LICENSE"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\JetBrainsMonoNerdFontMono-Regular.ttf"; DestDir: "{autofonts}"; FontInstall: "JetBrainsMono Nerd Font Mono"; Tasks: recommendedfont; Flags: onlyifdoesntexist uninsneveruninstall
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\JetBrainsMonoNerdFontMono-Bold.ttf"; DestDir: "{autofonts}"; FontInstall: "JetBrainsMono Nerd Font Mono Bold"; Tasks: recommendedfont; Flags: onlyifdoesntexist uninsneveruninstall
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\JetBrainsMonoNerdFontMono-Italic.ttf"; DestDir: "{autofonts}"; FontInstall: "JetBrainsMono Nerd Font Mono Italic"; Tasks: recommendedfont; Flags: onlyifdoesntexist uninsneveruninstall
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\JetBrainsMonoNerdFontMono-BoldItalic.ttf"; DestDir: "{autofonts}"; FontInstall: "JetBrainsMono Nerd Font Mono Bold Italic"; Tasks: recommendedfont; Flags: onlyifdoesntexist uninsneveruninstall
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\OFL.txt"; DestDir: "{app}\fonts"; Tasks: recommendedfont
Source: "{#PayloadDir}\JetBrainsMonoNerdFont\NOTICE.md"; DestDir: "{app}\fonts"; Tasks: recommendedfont
Source: "{tmp}\terminal-profile.json"; DestDir: "{localappdata}\Microsoft\Windows Terminal\Fragments\Surge"; Tasks: recommendedfont; Flags: external ignoreversion; ExternalSize: 512

[Tasks]
Name: addtopath; Description: "Add Surge to my PATH"
Name: desktopicon; Description: "Create a desktop shortcut"; Flags: unchecked
Name: recommendedfont; Description: "Set up the recommended font for Surge (restart Windows Terminal after Setup)"; Flags: unchecked; Check: SupportsUserFonts

[Icons]
Name: "{userprograms}\Surge"; Filename: "{code:GetShortcutTarget}"; Parameters: "{code:GetShortcutArguments}"; WorkingDir: "{userdocs}"; IconFilename: "{app}\surge.exe"; IconIndex: 0
Name: "{userdesktop}\Surge"; Filename: "{code:GetShortcutTarget}"; Parameters: "{code:GetShortcutArguments}"; WorkingDir: "{userdocs}"; IconFilename: "{app}\surge.exe"; IconIndex: 0; Tasks: desktopicon

[InstallDelete]
Type: files; Name: "{localappdata}\Microsoft\Windows Terminal\Fragments\Surge\terminal-profile.json"; Tasks: not recommendedfont

[Code]
const
  EnvironmentKey = 'Environment';
  InstallerKey = 'Software\SurgeDM\Surge\Setup';
  UpdatePIDPrefix = '/SURGEUPDATEPID=';
  SynchronizeAccess = $00100000;
  ErrorInvalidParameter = 87;
  WaitObjectSignaled = 0;
  TerminalAlias = '{localappdata}\Microsoft\WindowsApps\wt.exe';
  TerminalProfileGUID = '{64df35a8-b0ac-4f68-89e7-6d30af4961f5}';

function SupportsUserFonts: Boolean;
var
  Windows: TWindowsVersion;
begin
  GetWindowsVersionEx(Windows);
  Result := (Windows.Major > 10) or ((Windows.Major = 10) and (Windows.Build >= 17134));
end;

function UseTerminalProfile: Boolean;
begin
  Result := WizardIsTaskSelected('recommendedfont') and FileExists(ExpandConstant(TerminalAlias));
end;

function GetShortcutTarget(Param: String): String;
begin
  if UseTerminalProfile then
    Result := ExpandConstant(TerminalAlias)
  else
    Result := ExpandConstant('{app}\surge.exe');
end;

function GetShortcutArguments(Param: String): String;
begin
  Result := '';
  if UseTerminalProfile then
    Result := 'new-tab -p "' + TerminalProfileGUID + '"';
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  ProfilePath, CommandLine: String;
  Data: AnsiString;
  Profile: String;
begin
  Result := '';
  if not WizardIsTaskSelected('recommendedfont') then
    Exit;
  ExtractTemporaryFile('terminal-profile.json');
  ProfilePath := ExpandConstant('{tmp}\terminal-profile.json');
  if not LoadStringFromFile(ProfilePath, Data) then
  begin
    Result := 'Could not read the bundled Surge Windows Terminal profile.';
    Exit;
  end;
  Profile := String(Data);
  CommandLine := ExpandConstant('{app}\surge.exe');
  StringChangeEx(CommandLine, '\', '\\', True);
  StringChangeEx(Profile, '@SURGE_COMMAND@', '\"' + CommandLine + '\"', True);
  if not SaveStringToFile(ProfilePath, UTF8Encode(Profile), False) then
    Result := 'Could not prepare the Surge Windows Terminal profile.';
end;

procedure ApplyTerminalFont;
var
  Arguments: String;
  ExitCode: Integer;
begin
  ExtractTemporaryFile('set-terminal-font.ps1');
  Arguments := '-NoProfile -NonInteractive -ExecutionPolicy Bypass -File ' +
    AddQuotes(ExpandConstant('{tmp}\set-terminal-font.ps1')) + ' -LocalAppData ' +
    AddQuotes(ExpandConstant('{localappdata}'));
  if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    Arguments, '', SW_HIDE, ewWaitUntilTerminated, ExitCode) or (ExitCode <> 0) then
  begin
    Log('Could not update the existing Surge Windows Terminal profile. Exit code: ' + IntToStr(ExitCode));
    SuppressibleMsgBox('Restart Windows Terminal to load the Surge font profile.', mbInformation, MB_OK, IDOK);
  end;
end;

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
  if WizardIsTaskSelected('recommendedfont') then
    ApplyTerminalFont;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usPostUninstall then
    RemoveFromPath;
end;
