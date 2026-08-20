-- 懒人精灵启动更新模块。
-- 请在加载本模块前通过 _G.LR_UPDATE_CONFIG 提供服务器和版本配置。
local externalConfig = type(_G.LR_UPDATE_CONFIG) == "table" and _G.LR_UPDATE_CONFIG or {}
local updateConfig = {
	serverBase = tostring(externalConfig.serverBase or ""),
	appID = tostring(externalConfig.appID or "default"),
	localVersionName = tostring(externalConfig.localVersionName or "1.0"),
	timeoutSeconds = tonumber(externalConfig.timeoutSeconds) or 8
}

local function normalizeServerBase(value)
	value = tostring(value or ""):match("^%s*(.-)%s*$")
	local schemeLength = 0
	if value:sub(1, 7) == "http://" then
		schemeLength = 7
	elseif value:sub(1, 8) == "https://" then
		schemeLength = 8
	end
	if schemeLength == 0 or value:sub(schemeLength + 1):match("[^/]") == nil then
		return nil
	end
	return (value:gsub("/+$", ""))
end

local function writeUpdateLog(level, message)
	local text = "启动更新：" .. tostring(message)
	local successLogger = _G["记录成功"]
	local warningLogger = _G["记录警告"]
	local flowLogger = _G["记录流程"]
	if level == "success" and type(successLogger) == "function" then
		successLogger(text)
	elseif level == "warning" and type(warningLogger) == "function" then
		warningLogger(text)
	elseif type(flowLogger) == "function" then
		flowLogger(text)
	else
		print("[" .. tostring(level) .. "] " .. text)
	end
end

local function splitVersion(version)
	local parts = {}
	for numberText in string.gmatch(tostring(version or ""), "%d+") do
		parts[#parts + 1] = tonumber(numberText) or 0
	end
	return parts
end

local function isRemoteVersionNewer(remoteVersion, localVersion)
	local remoteNumber = tonumber(tostring(remoteVersion or ""):match("^%s*(%d+)%s*$"))
	local localNumber = tonumber(tostring(localVersion or ""):match("^%s*(%d+)%s*$"))
	if remoteNumber ~= nil and localNumber ~= nil then
		return remoteNumber > localNumber
	end

	local remoteParts = splitVersion(remoteVersion)
	local localParts = splitVersion(localVersion)
	local partCount = math.max(#remoteParts, #localParts)
	for index = 1, partCount do
		local remotePart = remoteParts[index] or 0
		local localPart = localParts[index] or 0
		if remotePart ~= localPart then
			return remotePart > localPart
		end
	end

	return false
end

local function runUpdateCheck()
	local serverBase = normalizeServerBase(updateConfig.serverBase)
	if serverBase == nil then
		writeUpdateLog("warning", "未配置更新服务器，跳过更新检查")
		return false
	end
	if updateConfig.appID:match("^[a-z0-9][a-z0-9_-]*$") == nil then
		writeUpdateLog("warning", "软件标识格式无效，跳过更新检查")
		return false
	end
	local apiURL = serverBase .. "/api/version/" .. updateConfig.appID
	local response, statusCode = httpGet(apiURL, updateConfig.timeoutSeconds)
	if tonumber(statusCode) ~= 200 or type(response) ~= "string" then
		writeUpdateLog("warning", "版本接口不可用，继续运行当前版本，状态码=" .. tostring(statusCode))
		return false
	end

	local decodeOK, release = pcall(jsonLib.decode, response)
	if not decodeOK or type(release) ~= "table" or tonumber(release.status) ~= 1 then
		writeUpdateLog("warning", "版本数据无效，继续运行当前版本")
		return false
	end

	local currentVersionCode = tostring(getScriptVersion())
	local remoteVersion = tostring(release.version or "")
	local compareVersion = currentVersionCode
	if string.find(remoteVersion, ".", 1, true) ~= nil then
		compareVersion = updateConfig.localVersionName
	end

	writeUpdateLog("flow", "当前版本=" .. compareVersion .. "，服务器版本=" .. remoteVersion)
	if remoteVersion == "" or not isRemoteVersionNewer(remoteVersion, compareVersion) then
		writeUpdateLog("flow", "当前已是最新版本")
		return false
	end

	local fileName = tostring(release.file_name or "")
	if string.lower(fileName):sub(-4) ~= ".lrj" then
		writeUpdateLog("warning", "服务器文件不是 lrj 更新包，跳过安装")
		return false
	end

	local downloadURL = tostring(release.direct_download_url or "")
	local hasDirectURL = string.find(downloadURL, "http://", 1, true) == 1 or
		string.find(downloadURL, "https://", 1, true) == 1
	if not hasDirectURL then
		local relativeDownloadURL = tostring(release.download_url or "")
		if relativeDownloadURL:sub(1, 10) ~= "/download/" then
			writeUpdateLog("warning", "下载地址格式无效，继续运行当前版本")
			return false
		end
		downloadURL = serverBase .. relativeDownloadURL
	end

	local packagePath = getWorkPath() .. "/music_update.lrj"
	if fileExist(packagePath) then
		delfile(packagePath)
	end

	writeUpdateLog("flow", "发现新版本，开始下载：" .. remoteVersion)
	local downloadResult = downloadFile(downloadURL, packagePath)
	if tonumber(downloadResult) ~= 0 or not fileExist(packagePath) then
		if fileExist(packagePath) then
			delfile(packagePath)
		end
		writeUpdateLog("warning", "更新包下载失败，继续运行当前版本")
		return false
	end

	local expectedSize = tonumber(release.size) or 0
	local actualSize = tonumber(fileSize(packagePath)) or -1
	if expectedSize <= 0 or actualSize ~= expectedSize then
		delfile(packagePath)
		writeUpdateLog(
			"warning",
			"更新包大小校验失败，继续运行当前版本，期望=" ..
				tostring(expectedSize) .. "，实际=" .. tostring(actualSize)
		)
		return false
	end

	local installOK, installResult = pcall(installLrPkg, packagePath)
	if not installOK or installResult == false or installResult == -1 then
		delfile(packagePath)
		writeUpdateLog("warning", "更新包安装失败，继续运行当前版本")
		return false
	end

	writeUpdateLog("success", "新版本安装完成，准备重启脚本：" .. remoteVersion)
	toast("更新完成，正在重启脚本")
	sleep(1000)
	local restartOK, restartError = pcall(restartScript)
	if not restartOK then
		writeUpdateLog("warning", "脚本重启失败，继续运行当前版本：" .. tostring(restartError))
		return false
	end

	return true
end

function checkScriptUpdate()
	local checkOK, updatedOrError = pcall(runUpdateCheck)
	if not checkOK then
		writeUpdateLog("warning", "检查异常，已忽略并继续执行：" .. tostring(updatedOrError))
		return false
	end
	return updatedOrError == true
end
