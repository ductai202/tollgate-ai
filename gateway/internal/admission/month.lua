-- Returns the month of a time in ms since 1970, in UTC, as "202612". Redis gives
-- scripts no calendar. This is the usual conversion of days to a date, with years
-- that begin in March, so that the leap day is the last day of a year.
local function month_of(ms)
  local floor = math.floor
  local days = floor(ms / 86400000) + 719468
  local era = floor(days / 146097)
  local of_era = days - era * 146097
  local year = floor((of_era - floor(of_era / 1460) + floor(of_era / 36524) - floor(of_era / 146096)) / 365)
  local of_year = of_era - (365 * year + floor(year / 4) - floor(year / 100))
  local month = floor((5 * of_year + 2) / 153) + 3
  year = year + era * 400
  if month > 12 then month, year = month - 12, year + 1 end
  return string.format('%04d%02d', year, month)
end

