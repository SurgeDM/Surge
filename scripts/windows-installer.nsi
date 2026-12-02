Unicode true
!include "MUI2.nsh"
!include "x64.nsh"

!define UNINSTALL_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\SurgeDM.Surge"

Name "Surge {{ .Version }}"
OutFile "{{ .Name }}.exe"
InstallDir "$LOCALAPPDATA\Programs\Surge"
InstallDirRegKey HKCU "${UNINSTALL_KEY}" "InstallLocation"
RequestExecutionLevel user

!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Function .onInit
  !if "{{ .Arch }}" == "arm64"
    ${IfNot} ${IsNativeARM64}
      MessageBox MB_OK|MB_ICONSTOP "This setup requires Windows on ARM64." /SD IDOK
      Abort
    ${EndIf}
  !else if "{{ .Arch }}" == "x64"
    ${IfNot} ${IsNativeAMD64}
      MessageBox MB_OK|MB_ICONSTOP "Use the Surge setup for your Windows architecture." /SD IDOK
      Abort
    ${EndIf}
  !endif
FunctionEnd

Section "Surge"
  SetShellVarContext current
  SetOutPath "$INSTDIR"
  SetOverwrite on
  File "{{ .Binary }}"
  File "LICENSE"
  WriteUninstaller "$INSTDIR\uninstall.exe"
  SetOutPath "$PROFILE"
  CreateShortcut "$SMPROGRAMS\Surge.lnk" "$INSTDIR\surge.exe"

  WriteRegStr HKCU "${UNINSTALL_KEY}" "DisplayName" "Surge"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "DisplayVersion" "{{ .Version }}"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "Publisher" "SurgeDM"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "UninstallString" '$\"$INSTDIR\uninstall.exe$\"'
  WriteRegDWORD HKCU "${UNINSTALL_KEY}" "NoModify" 1
  WriteRegDWORD HKCU "${UNINSTALL_KEY}" "NoRepair" 1
SectionEnd

Section "Uninstall"
  SetShellVarContext current
  Delete "$INSTDIR\surge.exe"
  Delete "$INSTDIR\LICENSE"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\Surge.lnk"
  DeleteRegKey HKCU "${UNINSTALL_KEY}"
SectionEnd
