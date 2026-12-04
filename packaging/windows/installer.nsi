; LowQuery setup for Windows (packaging/windows/build.sh builds it).
;
; Installs over a Tauri build of LowQuery (0.5.x) in place, so those copies
; update to this one through their own updater. It keeps the Tauri layout:
;   - per-user install in %LOCALAPPDATA%\LowQuery, no administrator rights;
;   - lowquery.exe and uninstall.exe;
;   - HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\LowQuery with the
;     same values, and HKCU\Software\LowBloat\LowQuery = install folder;
;   - Start Menu shortcut LowQuery.lnk (AppUserModelID dev.lowbloat.lowquery).
; Modelled on Tauri's NSIS template (tauri-cli 2.12.3), without its plugin.
;
; Command line:
;   /S          silent
;   /P          passive: progress only, no questions, closes itself
;   /UPDATE     an update: leaves the user's shortcuts as they are
;   /NS         no shortcuts
;   /R          start LowQuery when done (with /S or /P), with what follows /ARGS
;   /D=<dir>    install folder (last argument)
; The Tauri updater runs the setup with "/P /UPDATE /R /ARGS <args>".
;
; Defined by the build: VERSION (X.Y.Z), APPEXE (the built lowquery.exe) and
; OUTFILE (the setup to write).

Unicode true
ManifestDPIAware true
ManifestDPIAwareness PerMonitorV2
SetCompressor /SOLID lzma

!ifndef VERSION
  !error "Build with -DVERSION=X.Y.Z -DAPPEXE=<lowquery.exe> -DOUTFILE=<setup.exe>"
!endif
!ifndef APPEXE
  !error "Build with -DAPPEXE=<lowquery.exe>"
!endif
!ifndef OUTFILE
  !error "Build with -DOUTFILE=<setup.exe>"
!endif

!include MUI2.nsh
!include FileFunc.nsh
!include LogicLib.nsh
!include WordFunc.nsh
!include x64.nsh
!include "Win\COM.nsh"
!include "Win\Propkey.nsh"
!include "Win\RestartManager.nsh"

!define PRODUCTNAME "LowQuery"
!define MANUFACTURER "LowBloat"
!define MAINBINARYNAME "lowquery"
!define BUNDLEID "dev.lowbloat.lowquery"
!define COPYRIGHT "Copyright © 2026 LowBloat. Licensed under AGPL-3.0-only."
!define UNINSTKEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\${PRODUCTNAME}"
!define MANUKEY "Software\${MANUFACTURER}"
!define MANUPRODUCTKEY "${MANUKEY}\${PRODUCTNAME}"
!define WEBVIEW2APPGUID "{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"
!define WEBVIEW2BOOTSTRAPPERURL "https://go.microsoft.com/fwlink/p/?LinkId=2124703"
!define /ifndef ERROR_MORE_DATA 234
!define /ifndef MAX_PATH 260
!define /ifndef SLGP_RAWPATH 0x4

Var PassiveMode
Var UpdateMode
Var NoShortcutMode
Var MsiMode
Var MsiProductCode

Name "${PRODUCTNAME}"
BrandingText "${COPYRIGHT}"
OutFile "${OUTFILE}"
RequestExecutionLevel user

; Only a marker: .onInit sets the real folder, keeping the previous one.
!define PLACEHOLDER_INSTALL_DIR "placeholder\${PRODUCTNAME}"
InstallDir "${PLACEHOLDER_INSTALL_DIR}"

VIProductVersion "${VERSION}.0"
VIAddVersionKey "ProductName" "${PRODUCTNAME}"
VIAddVersionKey "CompanyName" "${MANUFACTURER}"
VIAddVersionKey "FileDescription" "${PRODUCTNAME}"
VIAddVersionKey "LegalCopyright" "${COPYRIGHT}"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "ProductVersion" "${VERSION}"

!define MUI_ICON "${__FILEDIR__}\..\icons\icon.ico"
!define MUI_UNICON "${__FILEDIR__}\..\icons\icon.ico"

; Installer pages. Passive mode shows only the progress page.
!define MUI_PAGE_CUSTOMFUNCTION_PRE SkipIfPassive
!insertmacro MUI_PAGE_WELCOME
!define MUI_PAGE_CUSTOMFUNCTION_PRE SkipIfPassive
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_NOAUTOCLOSE
; The "show readme" checkbox creates the desktop shortcut, as in Tauri's setup.
!define MUI_FINISHPAGE_SHOWREADME
!define MUI_FINISHPAGE_SHOWREADME_TEXT "$(createDesktop)"
!define MUI_FINISHPAGE_SHOWREADME_FUNCTION CreateDesktopShortcut
!define MUI_FINISHPAGE_RUN
!define MUI_FINISHPAGE_RUN_FUNCTION RunMainBinary
!define MUI_PAGE_CUSTOMFUNCTION_PRE SkipIfPassive
!insertmacro MUI_PAGE_FINISH

; Uninstaller pages.
!define MUI_PAGE_CUSTOMFUNCTION_PRE un.SkipIfPassive
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "English"

LangString createDesktop ${LANG_ENGLISH} "Create desktop shortcut"
LangString appRunning ${LANG_ENGLISH} "${PRODUCTNAME} is running. Close it first, then try again."
LangString appRunningOkKill ${LANG_ENGLISH} "${PRODUCTNAME} is running.$\nClick OK to close it."
LangString failedToKillApp ${LANG_ENGLISH} "Could not close ${PRODUCTNAME}. Close it and try again."
LangString webview2Downloading ${LANG_ENGLISH} "Downloading the WebView2 runtime..."
LangString webview2Installing ${LANG_ENGLISH} "Installing the WebView2 runtime..."
LangString webview2Installed ${LANG_ENGLISH} "WebView2 runtime installed."
LangString webview2Failed ${LANG_ENGLISH} "Could not install the WebView2 runtime, which ${PRODUCTNAME} needs. Check the internet connection and try again."
LangString msiRemoving ${LANG_ENGLISH} "Removing the copy of ${PRODUCTNAME} installed for all users..."
LangString msiFailed ${LANG_ENGLISH} "Could not remove the copy of ${PRODUCTNAME} installed for all users (MSI). Remove it in Settings > Apps, then run this setup again."

; Ends the installation with an error. A silent install writes the message
; to the console it was started from, if any.
!macro FailInstall message
  ${If} ${Silent}
    System::Call 'kernel32::AttachConsole(i -1)i.r0'
    ${If} $0 <> 0
      System::Call 'kernel32::GetStdHandle(i -11)i.r0'
      FileWrite $0 "${message}$\r$\n"
    ${EndIf}
  ${EndIf}
  Abort "${message}"
!macroend

; Waits a few seconds for running copies of $INSTDIR\lowquery.exe to exit (the
; Tauri updater quits right after starting the setup), then closes them with
; the Restart Manager. Interactive installs ask first. From Tauri's
; CheckIfAppIsRunning, with the wait added.
!macro CloseRunningApp
  !define UniqueID ${__LINE__}
  !insertmacro RestartManager_StartSession $R0
  ${If} $R0 != ""
    !insertmacro RestartManager_RegisterFile $R0 "$INSTDIR\${MAINBINARYNAME}.exe"
    ${If} $0 = 0
      StrCpy $R5 0
      wait_${UniqueID}:
        ; ERROR_MORE_DATA: some process still has the file open.
        System::Call 'RSTRTMGR::RmGetList(p R0, *i .r1, *i .r2, p 0, *i .r3) i .r0'
        ${If} $0 = ${ERROR_MORE_DATA}
        ${AndIf} $R5 < 20
          Sleep 250
          IntOp $R5 $R5 + 1
          Goto wait_${UniqueID}
        ${EndIf}
      ${If} $0 = ${ERROR_MORE_DATA}
        IfSilent kill_${UniqueID}
        ${If} $PassiveMode <> 1
          MessageBox MB_OKCANCEL|MB_ICONEXCLAMATION "$(appRunningOkKill)" IDOK kill_${UniqueID}
          !insertmacro RestartManager_EndSession $R0
          Abort "$(appRunning)"
        ${EndIf}
        kill_${UniqueID}:
          DetailPrint "Closing ${PRODUCTNAME}..."
          System::Call 'RSTRTMGR::RmShutdown(p R0, i ${RmForceShutdown}, p 0) i .r0'
          ${If} $0 <> 0
            !insertmacro RestartManager_EndSession $R0
            !insertmacro FailInstall "$(failedToKillApp)"
          ${EndIf}
          Sleep 500
      ${EndIf}
    ${EndIf}
    !insertmacro RestartManager_EndSession $R0
  ${EndIf}
  !undef UniqueID
!macroend

; Shortcut helpers, from Tauri's utils.nsh.

; Sets the AppUserModelID on a shortcut, so pinned and running copies group.
!macro SetLnkAppUserModelId shortcut
  !insertmacro ComHlpr_CreateInProcInstance ${CLSID_ShellLink} ${IID_IShellLink} r0 ""
  ${If} $0 P<> 0
    ${IUnknown::QueryInterface} $0 '("${IID_IPersistFile}",.r1)'
    ${If} $1 P<> 0
      ${IPersistFile::Load} $1 '("${shortcut}", ${STGM_READWRITE})'
      ${IUnknown::QueryInterface} $0 '("${IID_IPropertyStore}",.r2)'
      ${If} $2 P<> 0
        System::Call 'Oleaut32::SysAllocString(w "${BUNDLEID}") i.r3'
        System::Call '*${SYSSTRUCT_PROPERTYKEY}(${PKEY_AppUserModel_ID})p.r4'
        System::Call '*${SYSSTRUCT_PROPVARIANT}(${VT_BSTR},,&i4 $3)p.r5'
        ${IPropertyStore::SetValue} $2 '($4,$5)'
        System::Call 'Oleaut32::SysFreeString($3)'
        System::Free $4
        System::Free $5
        ${IPropertyStore::Commit} $2 ""
        ${IUnknown::Release} $2 ""
        ${IPersistFile::Save} $1 '("${shortcut}",1)'
      ${EndIf}
      ${IUnknown::Release} $1 ""
    ${EndIf}
    ${IUnknown::Release} $0 ""
  ${EndIf}
!macroend

; Removes the app's jump list entries and recent destinations.
!macro DeleteAppUserModelId
  !insertmacro ComHlpr_CreateInProcInstance ${CLSID_DestinationList} ${IID_ICustomDestinationList} r1 ""
  ${If} $1 P<> 0
    ${ICustomDestinationList::DeleteList} $1 '("${BUNDLEID}")'
    ${IUnknown::Release} $1 ""
  ${EndIf}
  !insertmacro ComHlpr_CreateInProcInstance ${CLSID_ApplicationDestinations} ${IID_IApplicationDestinations} r1 ""
  ${If} $1 P<> 0
    ${IApplicationDestinations::SetAppID} $1 '("${BUNDLEID}")i.r0'
    ${If} $0 >= 0
      ${IApplicationDestinations::RemoveAllDestinations} $1 ''
    ${EndIf}
    ${IUnknown::Release} $1 ""
  ${EndIf}
!macroend

; Unpins a shortcut from Start and the taskbar.
!macro UnpinShortcut shortcut
  !insertmacro ComHlpr_CreateInProcInstance ${CLSID_StartMenuPin} ${IID_IStartMenuPinnedList} r0 ""
  ${If} $0 P<> 0
    System::Call 'SHELL32::SHCreateItemFromParsingName(ws, p0, g "${IID_IShellItem}", *p0r1)' "${shortcut}"
    ${If} $1 P<> 0
      ${IStartMenuPinnedList::RemoveFromList} $0 '(r1)'
      ${IUnknown::Release} $1 ""
    ${EndIf}
    ${IUnknown::Release} $0 ""
  ${EndIf}
!macroend

; Pushes 1 when the shortcut opens target, 0 otherwise. Changes $0 to $3.
!macro IsShortcutTarget shortcut target
  StrCpy $3 0
  !insertmacro ComHlpr_CreateInProcInstance ${CLSID_ShellLink} ${IID_IShellLink} r0 ""
  ${If} $0 P<> 0
    ${IUnknown::QueryInterface} $0 '("${IID_IPersistFile}", .r1)'
    ${If} $1 P<> 0
      ${IPersistFile::Load} $1 '("${shortcut}", ${STGM_READ})'
      System::Alloc MAX_PATH
      Pop $2
      ${IShellLink::GetPath} $0 '(.r2, ${MAX_PATH}, 0, ${SLGP_RAWPATH})'
      ${If} $2 == "${target}"
        StrCpy $3 1
      ${EndIf}
      System::Free $2
      ${IUnknown::Release} $1 ""
    ${EndIf}
    ${IUnknown::Release} $0 ""
  ${EndIf}
  Push $3
!macroend

; Deletes a shortcut, and its pins, when it opens this install.
!macro DeleteShortcutIfOurs shortcut
  !insertmacro IsShortcutTarget "${shortcut}" "$INSTDIR\${MAINBINARYNAME}.exe"
  Pop $0
  ${If} $0 = 1
    !insertmacro UnpinShortcut "${shortcut}"
    Delete "${shortcut}"
  ${EndIf}
!macroend

!macro ParseOptions
  ${GetOptions} $CMDLINE "/P" $PassiveMode
  ${IfNot} ${Errors}
    StrCpy $PassiveMode 1
  ${EndIf}
  ${GetOptions} $CMDLINE "/UPDATE" $UpdateMode
  ${IfNot} ${Errors}
    StrCpy $UpdateMode 1
  ${EndIf}
  ${GetOptions} $CMDLINE "/NS" $NoShortcutMode
  ${IfNot} ${Errors}
    StrCpy $NoShortcutMode 1
  ${EndIf}
!macroend

!macro SetContext
  SetShellVarContext current
  ${If} ${RunningX64}
    SetRegView 64
  ${EndIf}
!macroend

Function .onInit
  !insertmacro ParseOptions
  !insertmacro SetContext
  ${If} $INSTDIR == "${PLACEHOLDER_INSTALL_DIR}"
    StrCpy $INSTDIR "$LOCALAPPDATA\${PRODUCTNAME}"
    ; Where the previous setup (Tauri's or this one) installed.
    ReadRegStr $4 HKCU "${MANUPRODUCTKEY}" ""
    ${If} $4 != ""
      StrCpy $INSTDIR $4
    ${EndIf}
  ${EndIf}
FunctionEnd

Section "-WebView2"
  ; Installed if the registry lists any version, per machine or per user.
  ReadRegStr $4 HKLM "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\${WEBVIEW2APPGUID}" "pv"
  ${If} $4 == ""
  ${OrIf} $4 == "0.0.0.0"
    ReadRegStr $4 HKLM "SOFTWARE\Microsoft\EdgeUpdate\Clients\${WEBVIEW2APPGUID}" "pv"
  ${EndIf}
  ${If} $4 == ""
  ${OrIf} $4 == "0.0.0.0"
    ReadRegStr $4 HKCU "SOFTWARE\Microsoft\EdgeUpdate\Clients\${WEBVIEW2APPGUID}" "pv"
  ${EndIf}
  ; An update comes from a running copy, which had the runtime.
  ${If} $4 == ""
  ${OrIf} $4 == "0.0.0.0"
    ${If} $UpdateMode <> 1
      ; Microsoft's bootstrapper, downloaded as in Tauri's default
      ; (downloadBootstrapper), with curl.exe (Windows 10 1803+) or PowerShell.
      StrCpy $6 "$TEMP\MicrosoftEdgeWebview2Setup.exe"
      Delete $6
      DetailPrint "$(webview2Downloading)"
      nsExec::ExecToLog '"$SYSDIR\curl.exe" --fail --silent --show-error --location --output "$6" "${WEBVIEW2BOOTSTRAPPERURL}"'
      Pop $0
      ${IfNot} ${FileExists} $6
        ${WordReplace} $6 "'" "''" "+" $7
        nsExec::ExecToLog `"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; Invoke-WebRequest -UseBasicParsing -Uri '${WEBVIEW2BOOTSTRAPPERURL}' -OutFile '$7'"`
        Pop $0
      ${EndIf}
      ${IfNot} ${FileExists} $6
        !insertmacro FailInstall "$(webview2Failed)"
      ${EndIf}
      DetailPrint "$(webview2Installing)"
      ExecWait '"$6" /silent /install' $1
      Delete $6
      ${If} $1 = 0
        DetailPrint "$(webview2Installed)"
      ${Else}
        !insertmacro FailInstall "$(webview2Failed)"
      ${EndIf}
    ${EndIf}
  ${EndIf}
SectionEnd

Section "-RemoveMsiInstall"
  ; LowQuery 0.5.x also shipped an MSI that installs for all users. Its
  ; updater falls back to this setup, which removes that copy (Windows asks
  ; for administrator rights) and installs per user instead, as Tauri's
  ; setup did.
  StrCpy $0 0
  ${Do}
    EnumRegKey $1 HKLM "SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall" $0
    ${If} $1 == ""
      ${Break}
    ${EndIf}
    IntOp $0 $0 + 1
    ReadRegStr $R0 HKLM "SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\$1" "DisplayName"
    ReadRegStr $R1 HKLM "SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\$1" "Publisher"
    ReadRegDWORD $R2 HKLM "SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\$1" "WindowsInstaller"
    ${If} "$R0|$R1" == "${PRODUCTNAME}|${MANUFACTURER}"
    ${AndIf} $R2 = 1
      StrCpy $MsiMode 1
      StrCpy $MsiProductCode $1
      ${Break}
    ${EndIf}
  ${Loop}

  ${If} $MsiMode = 1
    DetailPrint "$(msiRemoving)"
    StrCpy $R1 '"$SYSDIR\msiexec.exe" /x $MsiProductCode /norestart'
    ${If} $PassiveMode = 1
    ${OrIf} ${Silent}
      StrCpy $R1 "$R1 /passive"
    ${EndIf}
    ClearErrors
    ExecWait $R1 $0
    ${IfThen} ${Errors} ${|} StrCpy $0 1 ${|}
    ; 3010: removed, a restart finishes the job.
    ${If} $0 <> 0
    ${AndIf} $0 <> 3010
      !insertmacro FailInstall "$(msiFailed)"
    ${EndIf}
  ${EndIf}
SectionEnd

Section "-Install"
  SetOutPath $INSTDIR
  !insertmacro CloseRunningApp

  File "/oname=${MAINBINARYNAME}.exe" "${APPEXE}"
  WriteUninstaller "$INSTDIR\uninstall.exe"

  ; Where to install next time.
  WriteRegStr HKCU "${MANUPRODUCTKEY}" "" $INSTDIR

  ; A previous main binary with another name goes away.
  ReadRegStr $R0 HKCU "${UNINSTKEY}" "MainBinaryName"
  ${If} $R0 != ""
  ${AndIf} $R0 != "${MAINBINARYNAME}.exe"
    Delete "$INSTDIR\$R0"
  ${EndIf}

  ; Apps & features entry, value for value as Tauri's setup writes it.
  WriteRegStr HKCU "${UNINSTKEY}" "MainBinaryName" "${MAINBINARYNAME}.exe"
  WriteRegStr HKCU "${UNINSTKEY}" "DisplayName" "${PRODUCTNAME}"
  WriteRegStr HKCU "${UNINSTKEY}" "DisplayIcon" "$\"$INSTDIR\${MAINBINARYNAME}.exe$\""
  WriteRegStr HKCU "${UNINSTKEY}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${UNINSTKEY}" "Publisher" "${MANUFACTURER}"
  WriteRegStr HKCU "${UNINSTKEY}" "InstallLocation" "$\"$INSTDIR$\""
  WriteRegStr HKCU "${UNINSTKEY}" "UninstallString" "$\"$INSTDIR\uninstall.exe$\""
  WriteRegDWORD HKCU "${UNINSTKEY}" "NoModify" "1"
  WriteRegDWORD HKCU "${UNINSTKEY}" "NoRepair" "1"
  ${GetSize} "$INSTDIR" "/S=0K /G=0" $0 $1 $2
  IntFmt $0 "0x%08X" $0
  WriteRegDWORD HKCU "${UNINSTKEY}" "EstimatedSize" "$0"

  Call CreateStartMenuShortcut
  ; The finish page, which offers the desktop shortcut, is skipped.
  ${If} $PassiveMode = 1
  ${OrIf} ${Silent}
    Call CreateDesktopShortcut
  ${EndIf}

  ${If} $PassiveMode = 1
    SetAutoClose true
  ${EndIf}
SectionEnd

Function .onInstSuccess
  ; /R only applies without the finish page, which has its own checkbox.
  ${If} $PassiveMode = 1
  ${OrIf} ${Silent}
    ${GetOptions} $CMDLINE "/R" $R0
    ${IfNot} ${Errors}
      ${GetOptions} $CMDLINE "/ARGS" $R0
      Exec '"$INSTDIR\${MAINBINARYNAME}.exe" $R0'
    ${EndIf}
  ${EndIf}
FunctionEnd

Function RunMainBinary
  Exec '"$INSTDIR\${MAINBINARYNAME}.exe"'
FunctionEnd

; Updates keep the user's shortcuts, deleted ones included; they open the
; same path. Replacing the MSI copy, whose uninstaller removed its shortcuts,
; creates them.
Function CreateStartMenuShortcut
  ${If} $MsiMode <> 1
    ${If} $UpdateMode = 1
    ${OrIf} $NoShortcutMode = 1
      Return
    ${EndIf}
  ${EndIf}
  CreateShortcut "$SMPROGRAMS\${PRODUCTNAME}.lnk" "$INSTDIR\${MAINBINARYNAME}.exe"
  !insertmacro SetLnkAppUserModelId "$SMPROGRAMS\${PRODUCTNAME}.lnk"
FunctionEnd

Function CreateDesktopShortcut
  ${If} $MsiMode <> 1
    ${If} $UpdateMode = 1
    ${OrIf} $NoShortcutMode = 1
      Return
    ${EndIf}
  ${EndIf}
  CreateShortcut "$DESKTOP\${PRODUCTNAME}.lnk" "$INSTDIR\${MAINBINARYNAME}.exe"
  !insertmacro SetLnkAppUserModelId "$DESKTOP\${PRODUCTNAME}.lnk"
FunctionEnd

Function SkipIfPassive
  ${IfThen} $PassiveMode = 1 ${|} Abort ${|}
FunctionEnd

Function un.SkipIfPassive
  ${IfThen} $PassiveMode = 1 ${|} Abort ${|}
FunctionEnd

Function un.onInit
  !insertmacro ParseOptions
  !insertmacro SetContext
FunctionEnd

; Removes the program, its shortcuts and its registry entries. Connections,
; settings and the webview profile stay: they live outside the install folder
; (%APPDATA%\LowBloat, %LOCALAPPDATA%\LowBloat and Tauri's dev.lowbloat.lowquery).
Section Uninstall
  !insertmacro CloseRunningApp

  Delete "$INSTDIR\${MAINBINARYNAME}.exe"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"

  ${If} $UpdateMode <> 1
    !insertmacro DeleteAppUserModelId
    !insertmacro DeleteShortcutIfOurs "$SMPROGRAMS\${PRODUCTNAME}.lnk"
    !insertmacro DeleteShortcutIfOurs "$DESKTOP\${PRODUCTNAME}.lnk"
    ; Start at login, if the app was set to.
    DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "${PRODUCTNAME}"
    DeleteRegKey HKCU "${MANUPRODUCTKEY}"
    DeleteRegKey /ifempty HKCU "${MANUKEY}"
  ${EndIf}
  DeleteRegKey HKCU "${UNINSTKEY}"

  ${If} $PassiveMode = 1
  ${OrIf} $UpdateMode = 1
    SetAutoClose true
  ${EndIf}
SectionEnd
