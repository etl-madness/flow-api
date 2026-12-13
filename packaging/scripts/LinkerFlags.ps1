function Get-FlowExtraLinkerFlags {
    param([string]$Flags)

    if ($Flags -match '^\s*(?<quote>[''"])(?<flag>-X\s+[^\s''"]+)\k<quote>\s*$') {
        return $Matches.flag
    }
    return $Flags
}
