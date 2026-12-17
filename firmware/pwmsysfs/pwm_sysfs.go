package pwmsysfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

//PWM lines

type AWPWMPin struct {
	fd_period   *os.File
	fd_duty     *os.File
	fd_polarity *os.File
	fd_enable   *os.File
}

type pwmchip struct {
	chip, pwm int
}

var pin_to_pwmchip_map = map[string]pwmchip{
	"PE8":  pwmchip{0, 8},  //pwm8
	"PE9":  pwmchip{0, 9},  //pwm9
	"PE10": pwmchip{0, 10}, //pwm10
	"PH13": pwmchip{0, 6},  //pwm6
	"PH14": pwmchip{0, 7},  //pwm7
	"PH0":  pwmchip{0, 0},  //pwm0
}

func doesPathExist(name string) bool {
	_, err := os.Stat(name)
	return err == nil || !os.IsNotExist(err)
}

func findPWMChipDir(chipid int) (string, error) {
	chipdir := fmt.Sprintf("/sys/class/pwm/pwmchip%d/", chipid)
	if fst, err := os.Stat(chipdir); err == nil && fst != nil && fst.IsDir() {
		return chipdir, nil
	} else {
		return "", fmt.Errorf("Directory for PWMChip %d Not Found", chipid)
	}
}

func exportPWMonPWMChip(pwmchip_path string, pwmid int) (err error) {
	var exportfile *os.File
	exportfile, err = os.OpenFile(filepath.Join(pwmchip_path, "export"), os.O_WRONLY|os.O_SYNC, 0666)
	defer exportfile.Close()
	var numwritten int
	numwritten, err = exportfile.WriteString(fmt.Sprintf("%d\n", pwmid))
	if err != nil {
		return
	}
	if numwritten < 2 {
		return fmt.Errorf("Could not export pwm %d in %s", pwmid, pwmchip_path)
	}
	return nil
}

func NewPWMChipPWM(chipid, pwmid int) (pwm *AWPWMPin, err error) {
	var pwmchip_path string
	pwmchip_path, err = findPWMChipDir(chipid)
	if err != nil {
		return
	}
	pwm_path := filepath.Join(pwmchip_path, fmt.Sprintf("pwm%d", pwmid))
	if !doesPathExist(pwm_path) {
		//export pwm only if pwm is not alreay exported
		//otherwise kernel will return error
		if err = exportPWMonPWMChip(pwmchip_path, pwmid); err != nil {
			return
		}
	}
	pwm = new(AWPWMPin)
	pwm.fd_period, err = os.OpenFile(filepath.Join(pwm_path, "/period"), os.O_RDWR|os.O_SYNC, 0666)
	if err != nil {
		return
	}

	pwm.fd_duty, err = os.OpenFile(filepath.Join(pwm_path, "/duty_cycle"), os.O_RDWR|os.O_SYNC, 0666)
	if err != nil {
		pwm.fd_period.Close()
		return
	}

	pwm.fd_polarity, err = os.OpenFile(filepath.Join(pwm_path, "/polarity"), os.O_RDWR|os.O_SYNC, 0666)
	if err != nil {
		pwm.fd_period.Close()
		pwm.fd_duty.Close()
		return
	}

	pwm.fd_enable, err = os.OpenFile(filepath.Join(pwm_path, "/enable"), os.O_RDWR|os.O_SYNC, 0666)
	if err != nil {
		pwm.fd_period.Close()
		pwm.fd_duty.Close()
		pwm.fd_polarity.Close()
		return
	}

	return
}

func NewAWPWMPin(pin string) (pwm *AWPWMPin, err error) {
	if pwmchip, lookup_ok := pin_to_pwmchip_map[pin]; lookup_ok {
		return NewPWMChipPWM(pwmchip.chip, pwmchip.pwm)
	} else {
		return nil, fmt.Errorf("Pin %s is not pwm function!\n", pin)
	}
}

func (pwm *AWPWMPin) Enable() (err error) {
	if _, err = pwm.fd_enable.WriteString("1\n"); err != nil {
		return
	}
	return nil
}

func (pwm *AWPWMPin) Disable() (err error) {
	if err = pwm.fd_duty.Truncate(0); err != nil {
		return
	}
	if _, err = pwm.fd_duty.WriteString("0\n"); err != nil {
		return
	}
	if err = pwm.SetPolarity(true); err != nil {
		return
	}
	return nil
}

func (pwm *AWPWMPin) SetPolarity(p bool) (err error) {
	pwm.fd_polarity.Truncate(0)
	if p {
		if _, err = pwm.fd_polarity.WriteString("normal\n"); err != nil {
			return
		}
	} else {
		if _, err = pwm.fd_polarity.WriteString("inversed\n"); err != nil {
			return
		}
	}
	return nil
}

func (pwm *AWPWMPin) SetPWM(period, duty time.Duration) {
	if duty > period {
		return
	}
	var buffer []byte = make([]byte, 32)
	pwm.fd_period.Seek(0, 0)
	numread, err := pwm.fd_period.Read(buffer)
	oldperiod, err := strconv.ParseInt(string(buffer[0:numread-1]), 10, 64)
	if err != nil {
		pwm.fd_duty.Truncate(0)
		pwm.fd_duty.WriteString("0\n")
	}

	pwm.fd_duty.Truncate(0)
	pwm.fd_period.Truncate(0)

	if period.Nanoseconds() > oldperiod {
		pwm.fd_period.WriteString(fmt.Sprintf("%d\n", period.Nanoseconds()))
		pwm.fd_duty.WriteString(fmt.Sprintf("%d\n", duty.Nanoseconds()))
	} else {
		pwm.fd_duty.WriteString(fmt.Sprintf("%d\n", duty.Nanoseconds()))
		pwm.fd_period.WriteString(fmt.Sprintf("%d\n", period.Nanoseconds()))
	}
}

func (pwm *AWPWMPin) GetPWM() (period, duty time.Duration) {
	var buffer []byte = make([]byte, 32)
	pwm.fd_period.Seek(0, 0)
	numread, err := pwm.fd_period.Read(buffer)
	oldperiod, err := strconv.ParseInt(string(buffer[0:numread-1]), 10, 64)
	if err == nil {
		period = time.Duration(oldperiod) * time.Nanosecond
	}
	pwm.fd_duty.Seek(0, 0)
	numread, err = pwm.fd_duty.Read(buffer)
	oldduty, err := strconv.ParseInt(string(buffer[0:numread-1]), 10, 64)
	if err == nil {
		duty = time.Duration(oldduty) * time.Nanosecond
	}
	return
}

// set PWM duty to fraction between 0.0 and 1.0
func (pwm *AWPWMPin) SetDuty(fraction float64) {
	if fraction > 1.0 {
		fraction = 1.0
	} else if fraction < 0.0 {
		fraction = 0.0
	}
	var buffer []byte = make([]byte, 32)
	pwm.fd_period.Seek(0, 0)
	numread, err := pwm.fd_period.Read(buffer)
	period, err := strconv.ParseInt(string(buffer[0:numread-1]), 10, 64)
	if err != nil {
		panic(err)
	}
	pwm.fd_duty.Truncate(0)
	pwm.fd_duty.WriteString(fmt.Sprintf("%d\n", uint(float64(period)*fraction)))
}

func (pwm *AWPWMPin) Close() {
	pwm.fd_duty.Close()
	pwm.fd_period.Close()
	pwm.fd_polarity.Close()
	pwm = nil
}

func (pwm *AWPWMPin) SetPWMFreq(freq_hz float64) {
	SetPWMFreq(pwm, freq_hz)
}

func (pwm *AWPWMPin) SetPWMFreqDuty(freq_hz, fraction float64) {
	SetPWMFreqDuty(pwm, freq_hz, fraction)
}

func (pwm *AWPWMPin) GetPWMFreqDuty() (freq_hz, fraction float64) {
	return GetPWMFreqDuty(pwm)
}

func (pwm *AWPWMPin) SetStepperRPM(rpm, stepsperrot float64) {
	SetStepperRPM(pwm, rpm*stepsperrot/60.0, 0.1)
}

func (pwm *AWPWMPin) GetStepperRPM(stepsperrot float64) float64 {
	return GetStepperRPM(pwm, stepsperrot)
}
