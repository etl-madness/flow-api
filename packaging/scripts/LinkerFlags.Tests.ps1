. (Join-Path $PSScriptRoot "LinkerFlags.ps1")

$cases = @(
    @{ Input = "'-X github.com/etl-madness/flowcore.DefaultSchema=etl'"; Expected = "-X github.com/etl-madness/flowcore.DefaultSchema=etl" }
    @{ Input = '"-X github.com/etl-madness/flowcore.DefaultSchema=etl"'; Expected = "-X github.com/etl-madness/flowcore.DefaultSchema=etl" }
    @{ Input = "-X github.com/etl-madness/flowcore.DefaultSchema=etl"; Expected = "-X github.com/etl-madness/flowcore.DefaultSchema=etl" }
    @{ Input = "-X 'example.com/pkg.Name=with spaces'"; Expected = "-X 'example.com/pkg.Name=with spaces'" }
    @{ Input = "'-X=example.com/pkg.Name=with spaces'"; Expected = "'-X=example.com/pkg.Name=with spaces'" }
)

foreach ($case in $cases) {
    $actual = Get-FlowExtraLinkerFlags $case.Input
    if ($actual -cne $case.Expected) {
        throw "Unexpected linker flags for '$($case.Input)': '$actual'"
    }
}
Write-Host "Linker flag tests passed."
