# 临时脚本：通过 OKX 私有 API 拉取实盘持仓与余额（只读，不下单）
$ErrorActionPreference = 'Stop'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$cfg = Get-Content (Join-Path $PSScriptRoot '..\config.json') -Raw | ConvertFrom-Json
$key = $cfg.okx_real.api_key
$secret = $cfg.okx_real.secret_key
$pass = $cfg.okx_real.passphrase
$proxy = $cfg.proxy

function Get-OKXPrivate($path) {
    $ts = [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ss.fffZ')
    $prehash = $ts + 'GET' + $path
    $hmac = New-Object System.Security.Cryptography.HMACSHA256
    $hmac.Key = [Text.Encoding]::UTF8.GetBytes($secret)
    $sig = [Convert]::ToBase64String($hmac.ComputeHash([Text.Encoding]::UTF8.GetBytes($prehash)))
    $headers = @{
        'OK-ACCESS-KEY'        = $key
        'OK-ACCESS-SIGN'       = $sig
        'OK-ACCESS-TIMESTAMP'  = $ts
        'OK-ACCESS-PASSPHRASE' = $pass
        'Content-Type'         = 'application/json'
    }
    $resp = Invoke-RestMethod -Uri ("https://www.okx.com" + $path) -Headers $headers -Proxy $proxy -TimeoutSec 30
    return $resp
}

Write-Output '===== ACCOUNT BALANCE ====='
$bal = Get-OKXPrivate '/api/v5/account/balance?ccy=USDT'
$bal | ConvertTo-Json -Depth 10

Write-Output '===== POSITIONS ====='
$pos = Get-OKXPrivate '/api/v5/account/positions'
$pos | ConvertTo-Json -Depth 10
