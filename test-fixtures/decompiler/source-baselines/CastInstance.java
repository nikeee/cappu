import java.lang.CharSequence;
import java.lang.Object;
import java.lang.String;

class CastInstance {

  String down(Object arg0) {
    return (String) arg0;
  }

  CharSequence up(String arg0) {
    return arg0;
  }

  boolean isStr(Object arg0) {
    return arg0 instanceof String;
  }

  int[] arr(Object arg0) {
    return (int[]) arg0;
  }
}
