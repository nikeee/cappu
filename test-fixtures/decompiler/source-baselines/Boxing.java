import java.lang.Boolean;
import java.lang.Character;
import java.lang.Double;
import java.lang.Float;
import java.lang.Integer;
import java.lang.Long;

class Boxing {

  Integer bi(int arg0) {
    return Integer.valueOf(arg0);
  }

  Long bl(long arg0) {
    return Long.valueOf(arg0);
  }

  Double bd(double arg0) {
    return Double.valueOf(arg0);
  }

  Float bf(float arg0) {
    return Float.valueOf(arg0);
  }

  Boolean bz(boolean arg0) {
    return Boolean.valueOf(arg0);
  }

  Character bc(char arg0) {
    return Character.valueOf(arg0);
  }

  int ui(Integer arg0) {
    return arg0.intValue();
  }

  long ul(Long arg0) {
    return arg0.longValue();
  }

  double ud(Double arg0) {
    return arg0.doubleValue();
  }

  boolean uz(Boolean arg0) {
    return arg0.booleanValue();
  }
}
